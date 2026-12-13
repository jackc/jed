-- | Relational query planning and execution (grammar.md §5–§34, cost.md §3). Plans push rows into a
-- sink that may stop the producer (the LIMIT short-circuit). Every metered event follows the
-- accrual rules of cost.md §3: page_read blocks before a scan's rows, storage_row_read at the top of
-- the scan loop, filter evaluation, then the blocking stages, then row_produced at projection.
module Jed.Query
  ( Plan (..)
  , QCtx (..)
  , DmlProbes (..)
  , planStatement
  , collectWindowCalls
  , catalogNames
  , tempDomain
  , mainDomain
  , addCteFor
  , refsInStatement
  , recursiveCteOrder
  , CteDef (..)
  , runPlan
  , collectPlan
  , collectTop
  , releaseRows
  , runInits
  , markKeyBound
  , queryHooks
  , baseHooks
  , storageKey
  , resolveAssignment
  , resolveAssignmentFolded
  , compileDomainCheck
  , domainPlanAt
  , tableRowValues
  , defaultText
  , aggregateNames
  , collectAggregates
  , recordDep
  , Rel (..)
  , planFrom
  , expandItems
  ) where

import Control.Exception (SomeException, catch, throw, throwIO, try)
import Control.Monad (foldM, foldM_, forM, forM_, join, unless, when, zipWithM, zipWithM_)
import qualified Data.ByteString as B
import Data.IORef
import qualified Data.IntSet as IS
import qualified Data.Set as S
import qualified Data.Map.Lazy as ML
import Data.Int (Int64)
import Data.List (elemIndex, find, findIndex, intercalate, isPrefixOf, nub, sortBy, sortOn, zip4)
import Data.Bits ((.&.), (.|.), xor)
import Jed.Utf8 (encode, utf8Length)
import Jed.Zone (utcZone)
import Jed.Render (renderValue, renderJson, quoteJsonString)
import qualified Data.Map.Strict as M
import qualified Data.IntMap.Strict as IM
import Data.Maybe (catMaybes, fromMaybe, isJust, isNothing, listToMaybe, mapMaybe, maybeToList)
import Jed.Ast
import Jed.AstUtil
import Jed.Casts
import Jed.Catalog
import Jed.Compare
import Jed.Decimal
import Jed.Encoding
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.Env
import Jed.Host
import Jed.Env (envCollation)
import qualified Jed.Collation as JC
import Jed.Gen.Scalars (castFacts)
import Jed.Meter
import Jed.Payload
import Jed.Resolve
import Jed.Estimate (ENode (..), Est (..), Units (..), Sel (..), noUnits, leafNode, estCost, literalValueOf, opNodes, satAddE, satPowE, estSel, addUnits, defaultDistinctValues, windowRows)
import Jed.Physical
import Jed.Parser (nestingOf, parseExpression)
import Jed.Access (Candidate (..), Bound (..))
import Jed.JsonFns (jsonBinary, jsonCall, jsonResolvedOp, Raw (..), rawParse, rawText, jsonImage, jsonbImage, jsonbKeyText)
import Jed.JsonCore (canonicalJson)
import Jed.JsonCore (parseJson, decodeCheck, jsonRoot, checkValueDepth)
import Jed.JsonTypes (Json (..), JsonPath)
import Jed.TemporalOps (temporalOp, temporalCall, negInterval, intervalScale)
import Jed.FormatOps (formatCall)
import Jed.Patterns (patternBinary, patternCall, regexSrf)
import Jed.TextBuild (textBuildCall)
import Jed.RangeFns (rangeCall, rangeBinary, rangeArith)
import Jed.JsonPathEval (pathBinary, pathCall, pathSrf)
import Jed.SqlJson (coerceJsonItem, jsonSqlCall, ResolvedBehavior (..), resolvePassing, passingItems, resolveBehavior, applyBehavior, contextJson, isSqlJsonError, jsonColumnValue)
import Jed.JsonPathEval (PathRun (..), runPath, chargeCompile)
import qualified Jed.JsonPathEval as JPE
import Jed.Arrays
import Jed.Join
import Jed.Sequences
import Jed.Storage.Cell
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Tree
import Jed.Types
import Jed.Value

-- | A planned query: output metadata and a row producer.
data Plan = Plan
  { plNames :: [String]
  , plTypes :: [SqlType]
  , plColls :: [Coll]
  , plRun :: Meter -> ([Value] -> IO Bool) -> IO ()
  , plExplain :: Maybe ENode -- ^ the selected physical plan with its estimate (explain.md)
  , plStreaming :: Bool -- ^ the bounded pull-scan lane (explain.md §4 LANE)
  }

runPlan :: Plan -> Meter -> ([Value] -> IO Bool) -> IO ()
runPlan = plRun

-- | Run a nested plan to completion, admitting each row it drains (memory.md §5.1 "Results": the
-- materialized emission drive). The caller owns the rows' charge and releases it ('releaseRows').
collectPlan :: Plan -> Meter -> IO [[Value]]
collectPlan p m = do
  ref <- newIORef []
  plRun p m (\row -> do
    when (memActive m) $ admitBytes m "drained row" (rowBytes row)
    modifyIORef' ref (row :)
    pure True)
  reverse <$> readIORef ref

-- | Run the statement's own plan: its rows go to the host's cursor, which holds them (a lazy drive
-- reserves nothing for the rows it hands out, memory.md §5.4).
collectTop :: Plan -> Meter -> IO [[Value]]
collectTop p m = do
  ref <- newIORef []
  plRun p m (\row -> modifyIORef' ref (row :) >> pure True)
  reverse <$> readIORef ref

-- | Release a drained buffer's charge.
releaseRows :: Meter -> String -> [[Value]] -> IO ()
releaseRows m label rows = when (memActive m) $ releaseBytes m label (sum (map rowBytes rows))

-- | Planning context shared by a statement's nested queries.
data QCtx = QCtx
  { qcSnapshot :: Snapshot
  , qcArgs :: [Value]
  , qcMeter :: Meter
  , qcCtes :: M.Map Name CteDef
  , qcOuter :: Maybe Resolver
  , qcHooksFor :: QCtx -> Hooks
  , qcInits :: IORef [(IORef Bool, Meter -> IO ())] -- ^ the block's setup actions: its key-bound IN / = ANY sources (cost.md §3)
  , qcDeps :: IORef [(Int, Name)] -- ^ relations and types the plan bound (0 table, 1 view, 3 type)
  , qcSeq :: IORef SeqState -- ^ statement-local sequence counters and session history
  , qcStars :: Maybe (IORef [(Select, Int, [Item])]) -- ^ CREATE VIEW's `*` expansions (views.md §5); planning without pushdown
  , qcProbes :: Maybe DmlProbes -- ^ EXPLAIN ANALYZE of a DML statement: its target scan's stages
  , qcViewBodies :: [(Name, Name)] -- ^ FROM aliases of view references that received a pushed conjunct (alias, view)
  , qcInlined :: [(Name, Name)] -- ^ (alias, CTE name): FROM aliases of CTE references planned as inlined bodies (EXPLAIN `CTE Scan`)
  , qcFkDefer :: Maybe (IORef [Snapshot -> IO ()]) -- ^ a data-modifying WITH's foreign-key checks, settled at its end (writable-cte.md §7)
  , qcInView :: Bool -- ^ planning a view body (a reference here is not one written outside any view, views.md §4.1)
  , qcCatalogBase :: Maybe Snapshot -- ^ a catalog relation's whole snapshot, when qcSnapshot is one domain (a view body plans against it)
  , qcRan :: IORef [IO ()] -- ^ the uncorrelated subqueries run so far, newest first: each entry forgets its result (a discarded lane attempt, cost.md §6.1)
  , qcShapeOnly :: Bool -- ^ analysis only: a data-modifying statement stops once its RETURNING shape is known ('ReturningShape')
  , qcNested :: Bool -- ^ planning a body or subquery: a WITH here is a nested WITH node (cte.md §7)
  }

-- | EXPLAIN ANALYZE attribution for a DML statement's own nodes (explain.md §3): the target scan,
-- its WHERE filter, and an INSERT … SELECT source plan as executed.
data DmlProbes = DmlProbes {dpRoot :: Probe, dpScan :: Probe, dpFilter :: Probe, dpFull :: Probe, dpSource :: IORef (Maybe ENode)}

recordDep :: QCtx -> Int -> Name -> IO ()
recordDep ctx k n = modifyIORef' (qcDeps ctx) ((k, n) :)

-- | Set up a query block: run its key-bound IN / = ANY sources not yet run, in registration order
-- (cost.md §3 "Subqueries": ON then WHERE, left to right). Every other uncorrelated subquery runs on
-- its first use ('initOnce').
runInits :: QCtx -> Meter -> IO ()
runInits ctx m = do
  inits <- readIORef (qcInits ctx)
  forM_ inits $ \(done, act) -> do
    d <- readIORef done
    unless d $ do
      writeIORef done True
      act m

registerInit :: QCtx -> (Meter -> IO ()) -> IO ()
registerInit ctx act = do
  done <- newIORef False
  modifyIORef' (qcInits ctx) (++ [(done, act)])

-- | An uncorrelated subquery (an initplan) runs at most once per statement, on its first use
-- (grammar.md §26, cost.md §3 "Subqueries", a decision): the first evaluation that reaches it runs
-- the body, charging its cost there, and keeps the result; one no evaluation reaches never runs.
-- A discarded lane attempt forgets what it ran ('qcRan'), so the row path runs it afresh.
initOnce :: QCtx -> (Meter -> IO a) -> IO (Meter -> IO a)
initOnce ctx act = do
  cell <- newIORef Nothing
  pure $ \m -> do
    kept <- readIORef cell
    case kept of
      Just v -> pure v
      Nothing -> do
        v <- metered m (act m)
        writeIORef cell (Just v)
        modifyIORef' (qcRan ctx) (writeIORef cell Nothing :)
        pure v

-- | The key-bound sources of a WHERE or join ON root (cost.md §3 "Key-bound sources run when the
-- block is set up", a pin): an uncorrelated `col IN (SELECT …)` / `col = ANY (SELECT …)` over a bare
-- column, not negated, whose values are point-capable for that column (memory.md §5.4), reached
-- through AND / OR alone. Each is registered to run when its block is set up.
markKeyBound :: QCtx -> Expression -> IO ()
markKeyBound ctx root = mapM_ (\arr -> registerInit ctx (\m -> () <$ exRun arr m)) (sources root)
  where
    sources e = case exNode e of
      NAnd x y -> sources x ++ sources y
      NOr x y -> sources x ++ sources y
      NChain xs -> concatMap sources xs
      NInSub _ s arr
        | NColumn _ <- exNode s
        , Just et <- tElement (exType arr)
        , pointCapable et (exType s) ->
            [arr]
      _ -> []
    -- A folded membership list can also cross float widths (memory.md §5.4).
    pointCapable a b =
      scalarKind a && scalarKind b
        && (tKind a == tKind b || (isFloat a && isFloat b) || (intOrDec a && intOrDec b && not (tKind a == KDecimal && tKind b == KDecimal)))
    intOrDec t = isInteger t || tKind t == KDecimal
    scalarKind t = tKind t `elem` [KBool, KI16, KI32, KI64, KF32, KF64, KText, KDecimal, KBytea, KUuid, KDate, KTimestamp, KTimestamptz, KTime, KInterval]

-- | A subquery body's own context: its block's key-bound sources set up when the body runs.
bodyCtx :: QCtx -> Resolver -> IO QCtx
bodyCtx ctx r = do
  setups <- newIORef []
  pure (nestedCtx ctx r) {qcInits = setups, qcNested = True}

data CteDef = CteDef
  { cdNames :: [Name]
  , cdTypes :: [SqlType]
  , cdColls :: [Coll]
  , cdRows :: IORef (Maybe [[Value]])
  , cdPlan :: Plan
  , cdRefs :: Int
  , cdMaterialized :: Bool -- ^ cte.md §3: buffered once, each reference scans the buffer
  , cdInline :: Maybe (Statement, [(Name, IORef (Maybe [[Value]]))]) -- ^ an inlinable body and the CTEs visible at its definition (planner.md §3.4)
  , cdRecursive :: Bool -- ^ use the seed estimate for references outside the recursive term
  , cdLocal :: Bool -- ^ this buffer belongs to a nested WITH and can change between evaluations
  , cdStarHidden :: Int -- ^ trailing columns `*` skips (recursive-cte.md §9)
  }

finallyIO :: IO a -> IO () -> IO a
finallyIO act after = do
  r <- act `catchSql` (\e -> after >> throwIO e)
  after
  pure r

-- Statements -------------------------------------------------------------------------------------

planStatement :: QCtx -> Statement -> IO Plan
planStatement ctx stmt = case stmt of
  SUnparsed d -> throwIO (unparsedError d)
  SSelect sel -> planSelect ctx sel
  SValues rows ords lim off -> planValuesQuery ctx rows ords lim off
  SSetOp {} -> planSetOp ctx stmt [] Nothing Nothing
  SQueryTail inner ords lim off -> case inner of
    SSetOp {} -> planSetOp ctx inner ords lim off
    _ -> planTail ctx inner ords lim off
  SWith recursive ctes body -> do
    forM_ (zip [0 :: Int ..] ctes) $ \(i, c) -> when (cteName c `elem` map cteName (take i ctes)) $ throwIO (sqlError "42712" ("WITH query name \"" ++ cteName c ++ "\" specified more than once"))
    -- a RECURSIVE list is planned in dependency order; a cycle is mutual recursion (recursive-cte.md §3)
    ordered <- if recursive then either throwIO pure (recursiveCteOrder ctes) else pure (zip [0 :: Int ..] ctes)
    let refsOf i cte
          | recursive = sum (map (refsInStatement (cteName cte)) ([cteBody c | (j, c) <- zip [0 :: Int ..] ctes, j /= i] ++ [body]))
          | otherwise = sum (map (refsInStatement (cteName cte)) (map cteBody (drop (i + 1) ctes) ++ [body]))
    ctx' <- foldM (\c (i, cte) -> addCte recursive c cte (refsOf i cte)) ctx ordered
    p <- planStatement ctx' body
    -- a materialized buffer belongs to one execution of the owning query (a correlated nested
    -- WITH runs again per outer row)
    let defs = [(c, d) | c <- ctes, Just d <- [M.lookup (cteName c) (qcCtes ctx')]]
        buffers = map (cdRows . snd) defs
        -- EXPLAIN (explain.md §5, estimator.md §8.3): each definition in authored order, then the
        -- primary; a materialized referenced body contributes once to the root
        cteNode (c, d) = do
          b <- plExplain (cdPlan d)
          let mat = cdMaterialized d || cdRecursive d
              be = enEst b
          pure (ENode ("CTE " ++ cteName c) (if cdRecursive d then "materialized; recursive" else if mat then "materialized" else "inlined") (Est (eRows be) (eLogical be) (if mat then eUnits be else noUnits)) [b | not (cdRefs d == 1 && isJust (cdInline d))])
        withNode = do
          pn <- plExplain p
          ds <- mapM cteNode defs
          let extra = foldl addUnits noUnits [eUnits (enEst b) | (_, d) <- defs, cdMaterialized d || cdRecursive d, cdRefs d > 0, Just b <- [plExplain (cdPlan d)]]
              pe = enEst pn
          pure (ENode "WITH" ("ctes=" ++ show (length ctes)) (Est (eRows pe) (eLogical pe) (addUnits (eUnits pe) extra)) (ds ++ [pn]))
    -- cleared after the run, not before: an initplan reading the buffer runs ahead of the primary
    pure p {plRun = \m sink -> plRun p m sink `finallyIO` mapM_ (`writeIORef` Nothing) buffers, plExplain = withNode}
  _ -> throwIO (featureNotSupported "statement cannot be used as a query")

-- | PostgreSQL's TopologicalSort over a WITH RECURSIVE list (recursive-cte.md §3): position by
-- position, the first remaining CTE with no unplaced dependency is swapped into place.
recursiveCteOrder :: [Cte] -> Either SqlError [(Int, Cte)]
recursiveCteOrder ctes = go (zip [0 :: Int ..] ctes) []
  where
    names = map cteName ctes
    -- Writes still execute in lexical order (writable-cte.md §3). A query
    -- CTE may need to move ahead of a write which references it.
    writes = not . isQueryStatement . cteBody
    depsOf (i, c) =
      [ j | (j, n) <- zip [0 ..] names, j /= i
          , refsInStatement n (cteBody c) > 0 || (j < i && writes c && writes (ctes !! j)) ]
    go [] _ = Right []
    go remaining placed =
      case break (\x -> all (`elem` placed) (depsOf x)) remaining of
        (_, []) -> Left (featureNotSupported "mutual recursion between WITH items is not implemented")
        (before, x : after) ->
          -- the swap: the chosen CTE takes this position, the displaced one moves to its slot
          let rest = case before of
                [] -> after
                (b0 : bs) -> bs ++ [b0] ++ after
           in (x :) <$> go rest (fst x : placed)

addCteFor :: Bool -> QCtx -> Cte -> Int -> IO QCtx
addCteFor = addCte

addCte :: Bool -> QCtx -> Cte -> Int -> IO QCtx
addCte recursive ctx cte refs
  | recursive && refsInStatement (cteName cte) (cteBody cte) > 0 = addRecursiveCte ctx cte
  | otherwise = do
      -- the body's key-bound sources set up with the statement, unless the body is inlined: its
      -- reference plans it again (and registers its own)
      inits <- newIORef []
      p <- planStatement ctx {qcNested = True, qcInits = inits} (cteBody cte)
      let names = if null (cteColumns cte) then plNames p else cteColumns cte ++ drop (length (cteColumns cte)) (plNames p)
      when (length (cteColumns cte) > length (plNames p)) $ throwIO (sqlError "42P10" ("WITH query \"" ++ cteName cte ++ "\" has " ++ show (length (plNames p)) ++ " columns available but " ++ show (length (cteColumns cte)) ++ " columns specified"))
      when (isJust (cteSearch cte) || isJust (cteCycle cte)) $ throwIO (syntaxError ("WITH query \"" ++ cteName cte ++ "\" is not recursive"))
      rows <- newIORef Nothing
      let materialized = case cteMaterialized cte of
            Just "materialized" -> True
            Just _ -> False
            Nothing -> refs >= 2
      -- named once, not MATERIALIZED, non-recursive: planned at its reference like a derived table
      let inline =
            if refs == 1 && not materialized && refsInStatement (cteName cte) (cteBody cte) == 0 && selectLike (cteBody cte)
              then Just (cteBody cte, [(n, cdRows d) | (n, d) <- M.toList (qcCtes ctx)])
              else Nothing
      when (isNothing inline) $ readIORef inits >>= \is -> modifyIORef' (qcInits ctx) (++ is)
      pure ctx {qcCtes = M.insert (cteName cte) (CteDef names (plTypes p) (plColls p) rows p refs materialized inline False (qcNested ctx) 0) (qcCtes ctx)}

-- | A recursive CTE (recursive-cte.md): anchor UNION [ALL] recursive term, materialized by the
-- working-table fixpoint; the self-reference scans the working table.
addRecursiveCte :: QCtx -> Cte -> IO QCtx
addRecursiveCte ctx cte = do
  let name = cteName cte
      notForm = sqlError "42P19" ("recursive query \"" ++ name ++ "\" does not have the form non-recursive-term UNION [ALL] recursive-term")
  let searchCycle = isJust (cteSearch cte) || isJust (cteCycle cte)
  (anchorSt, recSt, isAll) <- case cteBody cte of
    SSetOp l rt "union" allFlag -> pure (l, rt, allFlag)
    SQueryTail (SSetOp {}) _ _ _ -> throwIO (featureNotSupported "ORDER BY/LIMIT in a recursive query is not implemented")
    _ -> throwIO notForm
  -- PostgreSQL's checkWellFormedRecursion: each term walked once with a context (§6)
  seenRef <- newIORef False
  walkRecursion name seenRef RcNonRecursive anchorSt
  -- SEARCH / CYCLE need each side of the UNION to be one SELECT (recursive-cte.md §9.3)
  let isSetOp st = case st of
        SSetOp {} -> True
        SQueryTail i _ _ _ -> isSetOp i
        _ -> False
  when (searchCycle && isSetOp anchorSt) $ throwIO (featureNotSupported "with a SEARCH or CYCLE clause, the left side of the UNION must be a SELECT")
  when (searchCycle && isSetOp recSt) $ throwIO (syntaxError "with a SEARCH or CYCLE clause, the right side of the UNION must be a SELECT")
  -- the cycle mark constants are typed before the body is planned (PostgreSQL's order)
  mark <- forM (cteCycle cte) $ \(_, _, v, d, _) -> cycleMark ctx v d
  walkRecursion name seenRef RcOk recSt
  -- SEARCH / CYCLE carry their columns through the self-reference: it must be a relation of the
  -- right-hand SELECT's own FROM, through a wrapping WITH (§9.3)
  when searchCycle $ do
    let topSelect st = case st of
          SSelect sel -> Just sel
          SQueryTail i _ _ _ -> topSelect i
          SWith _ ctes body | name `notElem` map cteName ctes -> topSelect body
          _ -> Nothing
        directIn f = case f of
          FTable [n] _ _ -> n == name
          FJoin l r _ _ _ _ -> directIn l || directIn r
          FGrouped inner _ _ -> directIn inner
          _ -> False
    unless (maybe False (any directIn . selFrom) (topSelect recSt)) $
      throwIO (featureNotSupported ("with a SEARCH or CYCLE clause, the recursive reference to WITH query \"" ++ name ++ "\" must be at the top level of its right-hand SELECT"))
  -- then an aggregate at a query level that reads the reference directly (§6)
  recursionAggregates name recSt
  anchor <- planStatement ctx {qcNested = True} anchorSt
  -- UNION (not ALL) dedups the working rows: each column needs an equality operator
  unless isAll $ forM_ (plTypes anchor) (either throwIO pure . requireComparable)
  let names = if null (cteColumns cte) then plNames anchor else cteColumns cte ++ drop (length (cteColumns cte)) (plNames anchor)
      types = plTypes anchor
  when (length (cteColumns cte) > length names) $ throwIO (sqlError "42P10" ("WITH query \"" ++ name ++ "\" has " ++ show (length (plNames anchor)) ++ " columns available but " ++ show (length (cteColumns cte)) ++ " columns specified"))
  -- SEARCH / CYCLE: the added columns follow the CTE's own (recursive-cte.md §9)
  sc <- if searchCycle then Just <$> planSearchCycle ctx cte names types mark else pure Nothing
  let addedNames = maybe [] scNames sc
      addedTypes = maybe [] scTypes sc
      allNames = names ++ addedNames
      allTypes = types ++ addedTypes
      allColls = plColls anchor ++ map (const collNone) addedTypes
      nUser = length types
  working <- newIORef []
  -- the self-reference: a materialized buffer over the current working table
  let selfPlan = Plan allNames allTypes allColls (\m sink -> do
        rows <- readIORef working
        let go [] = pure ()
            go (row : rest) = do
              chargeN m costCteScanRow
              c <- sink row
              when c (go rest)
        go rows) Nothing False
  selfRows <- newIORef Nothing
  let selfDef = CteDef allNames allTypes allColls selfRows selfPlan 1 False Nothing False True (length addedNames)
      -- the recursive term carries the self-reference's added columns as hidden trailing outputs
      recSt' = if null addedNames then recSt else withCarried recSt
      withCarried st = case st of
        SSelect sel -> SSelect sel {selItems = selItems sel ++ [Item (ColName [selfLabel sel, n]) Nothing | n <- addedNames]}
        SQueryTail i o l f -> SQueryTail (withCarried i) o l f
        SWith rc ctes body -> SWith rc ctes (withCarried body)
        _ -> st
      selfLabel sel = head ([fromMaybe name alias | f <- selFrom sel, (qn, alias) <- tableRefs f, qn == [name]] ++ [name])
      tableRefs f = case f of
        FTable qn alias _ -> [(qn, alias)]
        FJoin l r _ _ _ _ -> tableRefs l ++ tableRefs r
        FGrouped inner _ _ -> tableRefs inner
        _ -> []
  recPlan <- planStatement ctx {qcNested = True, qcCtes = M.insert name selfDef {cdMaterialized = False} (qcCtes ctx)} recSt'
  when (length (plTypes recPlan) /= length types + length addedNames) $ throwIO (sqlError "42601" "each UNION query must have the same number of columns")
  -- the recursive term may not change the non-recursive term's collation (42P21)
  forM_ (zip3 types (plColls anchor) (plColls recPlan)) $ \(at, ac, rc) -> when (collatable at) $ do
    let merged = collMerge ac rc
        nameOf c = fromMaybe "C" (Jed.Expr.cName c)
    case merged of
      Right m | not (cConflict m) && nameOf m == nameOf ac -> pure ()
      _ -> throwIO (sqlError "42P21" ("recursive query \"" ++ name ++ "\" column has a collation in the non-recursive term that the recursive term changes"))
  forM_ (zip3 [1 :: Int ..] types (plTypes recPlan)) $ \(i, at, rt) -> do
    let unified = either (const Nothing) Just (common at rt)
        same = unified == Just at || (tKind rt == KUnknown) || (bareStrCol (i - 1) recSt' && literalAdapts at)
    -- a bare literal term converts at plan time in the type the other term chooses (types.md §5)
    when (bareStrCol (i - 1) recSt' && literalAdapts at) $ forM_ (bareStrTexts (i - 1) recSt') $ \txt -> literalValue (Just (qcMeter ctx)) txt at
    when (bareStrCol (i - 1) anchorSt && literalAdapts rt && tKind at == KText) $ forM_ (bareStrTexts (i - 1) anchorSt) $ \txt -> literalValue (Just (qcMeter ctx)) txt rt
    -- two array types that do not unify are 42846, as at any common-type site (types.md §4)
    case common at rt of
      Left e | tKind at == KArray && tKind rt == KArray && errCode e == "42846" -> throwIO e
      _ -> pure ()
    unless same $ throwIO (typeMismatch ("recursive query \"" ++ name ++ "\" column " ++ show i ++ " has type " ++ typeName at ++ " in non-recursive term but type " ++ maybe (typeName rt) typeName unified ++ " overall"))
  rows <- newIORef Nothing
  let run m sink = do
        cached <- readIORef rows
        result <- case cached of
          Just rs -> pure rs
          Nothing -> do
            anchorRows0 <- collectPlan anchor m
            anchorRows <- maybe (pure anchorRows0) (\p -> augmentRows m p False anchorRows0) sc
            -- UNION checks every row each step produces: hash_key per key byte (cost.md §3)
            let chargeKeys rs = unless isAll $ forM_ rs $ \row -> forM_ (take nUser row) $ \v ->
                  let p = payload v in when (p > 0) (chargeN m (p * costHashKey))
            chargeKeys anchorRows
            let seed = if isAll then anchorRows else dedupRows [] anchorRows
                -- query memory (memory.md §5.1/§5.3): each kept row is copied into the result; the
                -- drained rows are the working table, released when the next one replaces it
                keep rs = when (memActive m) $ admitBytes m "recursive result copy" (sum (map rowBytes rs))
                dropWork rs = releaseRows m "recursive working table" rs
            keep seed
            when (memActive m && not isAll) $ admitBytes m "recursive dedup entries" (sum (map entryBytes seed))
            let loop acc seen work = do
                  guard m
                  if null work
                    then pure (concat (reverse acc))
                    else do
                      writeIORef working work
                      produced0 <- collectPlan recPlan m
                      produced1 <- forM produced0 $ \row -> (++ drop nUser row) <$> zipWithM (\v t -> castValue (Just m) v t) (take nUser row) types
                      produced <- maybe (pure produced1) (\p -> augmentRows m p True produced1) sc
                      chargeKeys produced
                      let fresh = if isAll then produced else dedupRows seen produced
                      if isAll
                        then keep fresh
                        else when (memActive m) $ do
                          -- one row at a time, in the term's order: a duplicate is released at once,
                          -- a kept row reserves its dedup entry, then its result copy (memory.md §5.3)
                          let step sn row
                                | any (rowEqNull row) sn = releaseBytes m "recursive duplicates" (rowBytes row) >> pure sn
                                | otherwise = do
                                    admitBytes m "recursive dedup entries" (entryBytes row)
                                    admitBytes m "recursive result copy" (rowBytes row)
                                    pure (row : sn)
                          foldM_ step seen produced
                      dropWork work
                      loop (fresh : acc) (if isAll then seen else seen ++ fresh) fresh
            rs <- loop [seed] seed seed
            when (memActive m && not isAll) $ releaseBytes m "recursive dedup entries" (sum (map entryBytes rs))
            writeIORef rows (Just rs)
            pure rs
        let go [] = pure ()
            go (row : rest) = do
              chargeN m costCteScanRow
              c <- sink row
              when c (go rest)
        go result
      plan = Plan allNames allTypes allColls run (plExplain anchor) False
  pure ctx {qcCtes = M.insert name (CteDef allNames allTypes allColls rows plan 2 False Nothing True (qcNested ctx) 0) (qcCtes ctx)}
  where
    -- each row is a cost-ceiling check point; CYCLE drops a row whose parent closed a cycle, then
    -- the added columns are computed from the row's own columns (and its parent's)
    augmentRows m p recursiveRow rows = fmap catMaybes . forM rows $ \row -> do
      guard m
      let (frame, exprs) = if recursiveRow then (scRecFrame p, scRecursive p) else (scAnchorFrame p, scAnchor p)
      setFrame frame row
      keep <- case (recursiveRow, scFilter p) of
        (True, Just f) -> exRun f m >>= \v -> pure (not (isNull v) && boolOf v)
        _ -> pure True
      if not keep
        then pure Nothing
        else do
          vs <- mapM (\e -> exRun e m) exprs
          pure (Just (take (scUser p) row ++ vs))
    dedupRows seen = go seen []
      where
        go _ acc [] = reverse acc
        go sn acc (r : rs)
          | any (rowEqNull r) sn = go sn acc rs
          | otherwise = go (r : sn) (r : acc) rs
    rowEqNull a b = length a == length b && and (zipWith (\x y -> (isNull x && isNull y) || (not (isNull x) && not (isNull y) && valuesEqual x y)) a b)

-- | A recursive CTE's planned SEARCH / CYCLE columns (recursive-cte.md §9.2): the expressions over
-- an anchor row (its user columns) and over a recursive-term row (its user columns, then the
-- parent's added columns), and CYCLE's `parent.mark <> value` filter.
data SearchCycle = SearchCycle
  { scUser :: Int
  , scNames :: [Name]
  , scTypes :: [SqlType]
  , scAnchorFrame :: Frame
  , scAnchor :: [Expression]
  , scRecFrame :: Frame
  , scRecursive :: [Expression]
  , scFilter :: Maybe Expression
  }

-- | Type the CYCLE mark constants (§9.1): a bare string takes the other constant's type, the pair
-- takes the common type (42804), which needs equality (42883); two NULLs are text.
cycleMark :: QCtx -> Expr -> Expr -> IO (Expr, Expr, SqlType, SqlType)
cycleMark ctx v0 d0 = do
  frame <- newFrame
  r <- newResolver (qcArgs ctx) [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  let typeOf e = exType <$> resolve r e Nothing
      adapt e other = case e of
        Lit LString _ | tKind other `notElem` [KText, KUnknown] -> Cast e (TypeName (typeName other) (-1) (-1) 0 0 [])
        _ -> e
  vt0 <- typeOf v0
  dt0 <- typeOf d0
  let v = adapt v0 dt0
      d = adapt d0 vt0
  vt <- typeOf v
  dt <- typeOf d
  ty <- case (tKind vt == KUnknown, tKind dt == KUnknown) of
    (True, True) -> pure tText
    (True, False) -> pure dt
    (False, True) -> pure vt
    _ -> either (\_ -> throwIO (typeMismatch ("CYCLE types " ++ typeName vt ++ " and " ++ typeName dt ++ " cannot be matched"))) pure (common vt dt)
  either throwIO pure (requireComparable ty)
  pure (v, d, ty, dt)

planSearchCycle :: QCtx -> Cte -> [Name] -> [SqlType] -> Maybe (Expr, Expr, SqlType, SqlType) -> IO SearchCycle
planSearchCycle ctx cte names types mark = do
  let clauseCols what cols = forM (zip [0 :: Int ..] cols) $ \(i, c) -> do
        at <- maybe (throwIO (syntaxError (what ++ " column \"" ++ c ++ "\" not in WITH query column list"))) pure (elemIndex c names)
        when (c `elem` take i cols) $ throwIO (sqlError "42701" (what ++ " column \"" ++ c ++ "\" specified more than once"))
        pure at
  searchCols <- forM (cteSearch cte) $ \(_, by, setCol) -> do
    cs <- clauseCols "search" by
    when (setCol `elem` names) $ throwIO (syntaxError ("search sequence column name \"" ++ setCol ++ "\" already used in WITH query column list"))
    pure cs
  cycleCols <- forM (cteCycle cte) $ \(by, markCol, _, _, pathCol) -> do
    cs <- clauseCols "cycle" by
    forM_ [(markCol, "mark"), (pathCol, "path")] $ \(n, what) ->
      when (n `elem` names) $ throwIO (syntaxError ("cycle " ++ what ++ " column name \"" ++ n ++ "\" already used in WITH query column list"))
    when (markCol == pathCol) $ throwIO (syntaxError "cycle mark column name and cycle path column name are the same")
    pure cs
  case (cteSearch cte, cteCycle cte) of
    (Just (_, _, setCol), Just (_, markCol, _, _, pathCol)) ->
      forM_ [(markCol, "mark"), (pathCol, "path")] $ \(n, what) ->
        when (setCol == n) $ throwIO (syntaxError ("search sequence column name and cycle " ++ what ++ " column name are the same"))
    _ -> pure ()
  let userCol i = ColName ["*" ++ show i ++ "*"]
      addedCol k = ColName ["*added" ++ show k ++ "*"]
      rowOf cols = RowCtor (map userCol cols)
      arrayOf e = ArrayCtor [e] Nothing
      searchPart = case (cteSearch cte, searchCols) of
        (Just (breadth, _, setCol), Just cols)
          | breadth ->
              [(setCol, RowCtor (Lit LInteger "0" : map userCol cols), RowCtor (Binary "+" (Field (addedCol (0 :: Int)) (Just "f1")) (Lit LInteger "1") : map userCol cols))]
          | otherwise -> [(setCol, arrayOf (rowOf cols), Binary "||" (addedCol 0) (arrayOf (rowOf cols)))]
        _ -> []
      markK = length searchPart
      pathK = markK + 1
      cyclePart = case (cteCycle cte, cycleCols, mark) of
        (Just (_, markCol, _, _, pathCol), Just cols, Just (v, d, ty, dt)) ->
          let anchorDef = if dt /= ty && tKind dt /= KUnknown then Cast d (TypeName (typeName ty) (-1) (-1) 0 0 []) else d
              recMark = Conditional Nothing [(Quantified "=" (rowOf cols) "any" (Just (addedCol pathK)) Nothing, v)] d
           in [(markCol, anchorDef, recMark), (pathCol, arrayOf (rowOf cols), Binary "||" (addedCol pathK) (arrayOf (rowOf cols)))]
        _ -> []
      parts = searchPart ++ cyclePart
      filterSyn = case mark of
        Just (v, _, _, _) | not (null cyclePart) -> Just (Binary "<>" (addedCol markK) v)
        _ -> Nothing
      userBindings = [binding [] ("*" ++ show i ++ "*") t | (i, t) <- zip [0 :: Int ..] types]
  aFrame <- newFrame
  ar <- newResolver (qcArgs ctx) userBindings aFrame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  anchorEs <- forM parts $ \(_, a, _) -> resolve ar a Nothing
  let addedTypes = map exType anchorEs
  rFrame <- newFrame
  rr <- newResolver (qcArgs ctx) (userBindings ++ [binding [] ("*added" ++ show k ++ "*") t | (k, t) <- zip [0 :: Int ..] addedTypes]) rFrame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  recEs <- forM parts $ \(_, _, e) -> resolve rr e Nothing
  filt <- forM filterSyn $ \f -> resolve rr f Nothing
  pure (SearchCycle (length types) [n | (n, _, _) <- parts] addedTypes aFrame anchorEs rFrame recEs filt)

-- | MAX_VIEW_EXPANSIONS (views.md §4.1, cost.md §7e): one view reference written outside any view
-- body may expand to at most 1024 views, itself and every reference reached through it included,
-- each counted once per reference. A structural count over the catalog (saturating past the limit).
checkViewExpansions :: Snapshot -> Name -> IO ()
checkViewExpansions snap name =
  when (M.findWithDefault 1 name counts > maxViewExpansions) $
    throwIO (sqlError "54001" ("statement too complex: view \"" ++ name ++ "\" expands to more than " ++ show maxViewExpansions ++ " views"))
  where
    views = snViews snap
    -- a lazy map: each view's count is computed once, on demand, from its references' counts
    counts = ML.map expansion views
    expansion v =
      let body = viewQuery v
          candidates = S.toList (S.fromList [n | n <- relationNames body, n /= viewName v, M.member n views, isNothing (lookupTable snap n)])
       in min (maxViewExpansions + 1) (1 + sum [toInteger (refsInStatement n body) * M.findWithDefault 1 n counts | n <- candidates])

-- | The view nesting depth (views.md §4.1): a reference written at depth d plans its body at d, and
-- `d + the body's expanded depth > MAX_EXPR_DEPTH` is 54001 — exactly when the statement with every
-- view replaced by its parenthesized body would not parse.
checkViewDepth :: QCtx -> Name -> IO ()
checkViewDepth ctx name = do
  refs <- readIORef (mRefDepths (qcMeter ctx))
  let d = M.findWithDefault 0 name refs
      views = snViews (qcSnapshot ctx)
      -- per view: its body depth, or a reference's depth plus that view's expanded depth
      expanded = ML.map (\v -> case nestingOf True (viewDefinition v) of
        Nothing -> 0
        -- (a recursive view's body names itself through its CTE: not a view reference)
        Just (bodyDepth, rs) -> maximum (bodyDepth : [rd + ML.findWithDefault 0 rn expanded | (rn, rd) <- rs, rn /= viewName v, M.member rn views])) views
  when (d + ML.findWithDefault 0 name expanded > 256) $
    throwIO (sqlError "54001" "statement too complex: nesting depth exceeds the maximum of 256")

maxViewExpansions :: Integer
maxViewExpansions = 1024

-- | Every single-part relation name a statement's FROM items (at any depth) name, syntactically.
relationNames :: Statement -> [Name]
relationNames st = case st of
  SSelect sel -> concatMap fromNames (selFrom sel) ++ exprNames (selectExprs sel)
  SValues rows _ _ _ -> exprNames (concat rows)
  SSetOp a b _ _ -> relationNames a ++ relationNames b
  SQueryTail b ords l o -> relationNames b ++ exprNames (map oExpr ords ++ maybeToList l ++ maybeToList o)
  SWith _ ctes body -> concatMap (relationNames . cteBody) ctes ++ relationNames body
  _ -> []
  where
    fromNames f = case f of
      FTable qn _ _ -> [last qn]
      FJoin l r _ on _ _ -> fromNames l ++ fromNames r ++ exprNames (maybeToList on)
      FDerived b _ _ _ -> relationNames b
      FFunction fc _ _ _ _ -> exprNames (fArgs fc)
      FGrouped inner _ _ -> fromNames inner
      FJsonTable _ -> []
    exprNames = concatMap exprName
    exprName e = case e of
      Subquery b -> relationNames b
      Exists b -> relationNames b
      In x vs (Just b) _ -> exprName x ++ exprNames vs ++ relationNames b
      Quantified _ x _ a (Just b) -> exprName x ++ maybe [] exprName a ++ relationNames b
      ArrayCtor vs (Just b) -> exprNames vs ++ relationNames b
      _ -> exprNames (children e)
    selectExprs sel = map itemExpr (selItems sel) ++ maybeToList (selWhere sel) ++ selGroup sel ++ maybeToList (selHaving sel) ++ map oExpr (selOrder sel)

-- | The recursive term's FROM: the self-reference must be a direct relation, never inside a derived
-- table or on the nullable side of an outer join (recursive-cte.md §6).
checkFrom :: Name -> From -> IO ()
checkFrom name f = case f of
  FDerived b _ _ _ | refsInStatement name b > 0 -> throwIO (featureNotSupported "recursive reference in a derived table is not implemented")
  FJoin l r kind _ _ _ -> do
    let nullableRight = kind `elem` ["left", "full"]
        nullableLeft = kind `elem` ["right", "full"]
        refs side = refsInStatement name (SSelect emptySelectFrom {selFrom = [side]})
    when ((nullableRight && refs r > 0) || (nullableLeft && refs l > 0)) $
      throwIO (sqlError "42P19" ("recursive reference to query \"" ++ name ++ "\" must not appear within an outer join"))
    checkFrom name l
    checkFrom name r
  FGrouped inner _ _ -> checkFrom name inner
  _ -> pure ()
  where
    emptySelectFrom = Select [] Nothing [] Nothing Nothing False [] [] Nothing [] [] False

-- | How many times a name appears as a FROM relation in a statement (cte.md §3's static count;
-- an inner WITH that rebinds the name shadows it).
refsInStatement :: Name -> Statement -> Int
refsInStatement name st = case st of
  SSelect sel -> sum (map fromRefs (selFrom sel)) + exprsRefs (selectExprs sel)
  SValues rows ords l o -> exprsRefs (concat rows ++ map oExpr ords ++ maybeToList l ++ maybeToList o)
  SSetOp a b _ _ -> refsInStatement name a + refsInStatement name b
  SQueryTail b ords l o -> refsInStatement name b + exprsRefs (map oExpr ords ++ maybeToList l ++ maybeToList o)
  SWith rec ctes body
    -- A recursive list binds all its names together. A shadowing
    -- non-recursive definition still reads the outer name in its own body.
    | rec && name `elem` map cteName ctes -> 0
    | name `elem` map cteName ctes ->
        let (before, shadow) = break ((== name) . cteName) ctes
         in sum [refsInStatement name (cteBody c) | c <- before ++ take 1 shadow]
    | otherwise -> sum (map (refsInStatement name . cteBody) ctes) + refsInStatement name body
  SInsert {} -> maybe 0 (refsInStatement name) (insQuery st) + exprsRefs (concat (insRows st))
    + maybe 0 conflictRefs (insConflict st) + returningRefs (insReturning st)
  SUpdate {} -> sum (map fromRefs (updFrom st)) + exprsRefs (maybeToList (updWhere st) ++ map snd (updAssignments st)) + returningRefs (updReturning st)
  SDelete {} -> sum (map fromRefs (delUsing st)) + exprsRefs (maybeToList (delWhere st)) + returningRefs (delReturning st)
  SMerge {} -> fromRefs (mrgSource st) + exprRefs (mrgOn st) + returningRefs (mrgReturning st)
    + sum [exprsRefs (maybeToList (mwCondition w) ++ map snd (mwAssignments w) ++ mwValues w) | w <- mrgWhens st]
  _ -> 0
  where
    returningRefs = maybe 0 (exprsRefs . map itemExpr . retItems)
    conflictRefs c = exprsRefs ([x | (x, _, _, _) <- cfColumns c] ++ maybeToList (cfPredicate c) ++ map snd (cfAssignments c) ++ maybeToList (cfWhere c))
    windowExpressions w = wsPartition w ++ map oExpr (wsOrder w)
      ++ [x | frame <- maybeToList (wsFrame w), bound <- [wfStart frame, wfEnd frame], x <- maybeToList (fbOffset bound)]
    jsonInputs col = [x | action <- [jcOnEmpty col, jcOnError col], x <- maybeToList (action >>= jbValue)]
      ++ concatMap jsonInputs (jcChildren col)
    fromRefs f = case f of
      FTable qn _ _ -> if length qn == 1 && last qn == name then 1 else 0
      FJoin l r _ on _ _ -> fromRefs l + fromRefs r + exprsRefs (maybeToList on)
      FDerived b _ _ _ -> refsInStatement name b
      FFunction fc _ _ _ _ -> exprRefs (Call fc)
      FGrouped inner _ _ -> fromRefs inner
      FJsonTable jt -> exprsRefs (jtContext jt : map jpValue (jtPassing jt) ++ concatMap jsonInputs (jtColumns jt))
    exprsRefs = sum . map exprRefs
    exprRefs e = case e of
      Subquery b -> refsInStatement name b
      Exists b -> refsInStatement name b
      In x vs (Just b) _ -> exprRefs x + exprsRefs vs + refsInStatement name b
      Quantified _ x _ a (Just b) -> exprRefs x + maybe 0 exprRefs a + refsInStatement name b
      ArrayCtor vs (Just b) -> exprsRefs vs + refsInStatement name b
      WindowCall _ (Just w) _ -> exprsRefs (children e ++ windowExpressions w)
      Stored _ x -> exprRefs x
      _ -> exprsRefs (children e)
    selectExprs sel = map itemExpr (selItems sel) ++ maybeToList (selWhere sel) ++ selGroup sel
      ++ maybeToList (selHaving sel) ++ map oExpr (selOrder sel) ++ selDistinctOn sel
      ++ concatMap (windowExpressions . snd) (selWindows sel) ++ maybeToList (selLimit sel) ++ maybeToList (selOffset sel)

-- | A query with ORDER BY / LIMIT / OFFSET over an arbitrary inner query (a parenthesized one).
planTail :: QCtx -> Statement -> [Order] -> Maybe Expr -> Maybe Expr -> IO Plan
planTail ctx inner0 ords lim off = case strip inner0 of
  -- a parenthesized SELECT's own ORDER BY and the outer LIMIT (or the outer ORDER BY over an
  -- unordered SELECT) are one query's clauses: planned together (the ordered scan's top-N)
  SSelect sel
    | (null ords || null (selOrder sel)) && ((isNothing lim && isNothing off) || (isNothing (selLimit sel) && isNothing (selOffset sel))) ->
        planStatement ctx (SSelect sel {selOrder = if null ords then selOrder sel else ords, selLimit = maybe (selLimit sel) Just lim, selOffset = maybe (selOffset sel) Just off})
  inner -> do
    p <- planStatement ctx inner
    wrapOrderLimit ctx p ords lim off
  where
    strip st = case st of
      SQueryTail i [] Nothing Nothing -> strip i
      _ -> st

-- Hooks ------------------------------------------------------------------------------------------

-- | Subquery / function hooks bound to a planning context.
queryHooks :: QCtx -> Hooks
queryHooks ctx = qcHooksFor ctx ctx

baseHooks :: QCtx -> Hooks -> Hooks
baseHooks ctx h =
  h
    { hkSubquery = \r syn st isExists -> subqueryExpr ctx r st isExists
    , hkMembership = \r subj st neg -> case subj of
        RowCtor _ -> rowMembership ctx r subj st neg
        _ -> membershipExpr ctx r subj st neg
    , hkRowComparison = \r op lhs rhs -> case rhs of
        Subquery st -> rowComparison ctx r op lhs st
        _ -> throwIO (featureNotSupported "row comparison is not implemented yet")
    , hkRowCtor = rowConstructor
    , hkArrayCtor = \r es mst t -> case mst of
        Nothing -> arrayCtor r es t
        Just st -> arraySubquery ctx r st
    , hkAccess = arrayAccess
    , hkConcat = \x y xn yn -> Just <$> concatArrays x y xn yn
    , hkJsonOp = jsonResolvedOp
    , hkInitMark = do
        n <- length <$> readIORef (qcInits ctx)
        pure (modifyIORef' (qcInits ctx) (take n))
    , hkJsonSql = jsonSqlCall
    , hkTemporal = \op x y -> rangeArith op x y >>= maybe (temporalOp op x y) (pure . Just)
    , hkNegInterval = negInterval
    , hkQuantArray = quantArray
    , hkQuantified = \r op lhs quant st -> case lhs of
        RowCtor _ -> rowQuantified ctx r op lhs quant st
        _ -> quantSubquery ctx r op lhs quant st
    , hkBinary = \r op a b -> do
        pt0 <- pathBinary r op a b
        pt <- maybe (patternBinary r op a b) (pure . Just) pt0
        j <- maybe (jsonBinary r op a b) (pure . Just) pt
        case j of
          Just e -> pure (Just e)
          Nothing -> do
            x <- rangeBinary r op a b  -- falls through to the array operators on resolved operands
            maybe (hkBinary h r op a b) (pure . Just) x
    , hkCall = \r f -> rangeCall r f >>= \rc -> if isJust rc then pure rc else do
        x <- sequenceCall (qcSnapshot ctx) (qcSeq ctx) (recordDep ctx 2) (resolve r) f
        case x of
          Just e -> pure (Just e)
          Nothing -> do
            y <- arrayCall r f
            case y of
              Just e -> pure (Just e)
              Nothing -> do
                z0 <- pathCall r f
                z <- maybe (jsonCall r f) (pure . Just) z0
                case z of
                  Just e -> pure (Just e)
                  Nothing -> do
                    fo <- formatCall r f
                    w <- maybe (temporalCall r f) (pure . Just) fo
                    case w of
                      Just e -> pure (Just e)
                      Nothing -> do
                        pc <- patternCall r f
                        case pc of
                          Just e -> pure (Just e)
                          Nothing -> do
                            tb <- textBuildCall r f
                            maybe (hkCall h r f) (pure . Just) tb
    , hkField = fieldSelect
    -- host types are found after the built-ins and before the database's own (host-types.md §2)
    , hkNamedType = \n -> case hostTypeNamed (envHost (mEnv (qcMeter ctx))) n of
        Just t -> pure (Just t)
        Nothing -> case M.lookup n (snTypes (qcSnapshot ctx)) of
          Just t -> recordDep ctx 3 n >> pure (Just t)
          Nothing -> pure Nothing
    , hkDomainPlan = domainPlanAt ctx 0
    }

-- | A declaration-site type's domain check plan (domain.md §3), built from the statement's
-- catalog. Compiling a check that itself casts to a domain nests one level; 32 is the bound.
domainPlanAt :: QCtx -> Int -> SqlType -> IO (Maybe (Meter -> Value -> IO ()))
domainPlanAt ctx depth t0
  | not (hasDomain t0) = pure Nothing
  | otherwise = Just <$> build t0
  where
    types = snTypes (fromMaybe (qcSnapshot ctx) (qcCatalogBase ctx))
    noop _ _ = pure ()
    build ty = case tDomain ty of
      Just d -> direct d ty
      Nothing -> structural ty
    structural ty
      | tKind ty == KArray, Just et <- tElement ty, hasDomain et = do
          f <- build et
          pure $ \m v -> unless (isNull v) $ mapM_ (f m) (arrElems (arrOf v))
      | tKind ty == KComposite, any (hasDomain . fieldType) (tFields ty) = do
          fs <- forM (tFields ty) $ \fl -> if hasDomain (fieldType fl) then Just <$> build (fieldType fl) else pure Nothing
          pure $ \m v -> unless (isNull v) $ case vDatum v of
            DRow xs -> forM_ (zip fs xs) $ \(mf, x) -> maybe (pure ()) (\f -> f m x) mf
            _ -> pure ()
      | otherwise = pure noop
    chainOf d = case M.lookup d types >>= tDomainDef of
      Just def -> (d, def) : maybe [] chainOf (tDomain (ddBase def))
      Nothing -> []
    direct d ty = do
      let chain = chainOf d
          notNull = any (isJust . ddNotNull . snd) chain
          base = stripDomain ty
      inner <- structural ty {tDomain = Nothing}
      checks <- fmap concat . forM (reverse chain) $ \(_, def) ->
        forM (sortOn (\(n, _, _) -> n) (ddChecks def)) $ \(cn, txt, _) -> do
          run <- compileDomainCheck ctx depth base txt
          pure (cn, run)
      pure $ \m v -> do
        inner m v
        when (notNull && isNull v) $ throwIO (sqlError "23502" ("domain " ++ d ++ " does not allow null values"))
        forM_ checks $ \(cn, run) -> do
          ok <- run m v
          when (not (isNull ok) && not (boolOf ok)) $
            throwIO (sqlError "23514" ("value for domain " ++ d ++ " violates check constraint \"" ++ cn ++ "\""))

-- | One domain CHECK expression compiled with VALUE bound to the checked value.
compileDomainCheck :: QCtx -> Int -> SqlType -> String -> IO (Meter -> Value -> IO Value)
compileDomainCheck ctx depth base txt = do
  when (depth >= 32) $ throwIO (sqlError "54001" "domain check plans nest more than 32 levels deep")
  e <- either throwIO pure (parseExpression txt)
  frame <- newFrame
  let hooks = (queryHooks ctx) {hkDomainPlan = domainPlanAt ctx (depth + 1)}
  r <- newResolver [] [binding [] "value" base] frame Nothing hooks (Just (qcMeter ctx))
  ex <- resolve r e (Just tBool)
  pure $ \m v -> setFrame frame [v] >> exRun ex m

-- | ROW(...) / (a, b): an anonymous record, or the named composite its context supplies.
rowConstructor :: Resolver -> [Expr] -> Maybe SqlType -> Bool -> IO Expression
rowConstructor r vals context explicit = do
  let named = maybe False (\t -> tKind t == KComposite) context
      ctxFields = maybe [] tFields context
      cannotCast = sqlError "42846" "cannot cast type record to composite type"
  when (named && length ctxFields /= length vals) $ throwIO cannotCast
  parts <- forM (zip [0 :: Int ..] vals) $ \(i, v) -> do
    let wanted = if named then Just (fieldType (ctxFields !! i)) else Nothing
    e0 <-
      ( case wanted of
          Nothing -> resolve r v Nothing
          Just w -> if explicit then resolve r v (Just w) else resolveAssignment r v w
        )
        `catch` \(err :: SqlError) -> if errCode err `elem` ["42804", "0A000"] then throwIO cannotCast else throwIO err
    -- an anonymous record's bare NULL field stays untyped, so it compares against any field type
    let e = if tKind (exType e0) == KUnknown then constExpr (nullOf (fromMaybe (if isNullLiteral v then tUnknown else tText) wanted)) else e0
    forM_ wanted $ \w -> unless (castAllowed (exType e) w) $ throwIO cannotCast
    -- an explicit cast's field-by-field conversion is one cast node per field (composite.md §8; a
    -- string literal reads as the field's type directly),
    -- constant when its operand is; a range, array or unbounded text already of its type is the
    -- operand unchanged, as the scalar cast's identity (ranges.md §5, types.md §5)
    let identityCast w t = t == w && (tKind w `elem` [KRange, KArray] || (tKind w == KText && tMaxLength w < 0))
    e' <- case wanted of
      Just w | explicit && not (identityCast w (exType e)) && not (isStringLit v) ->
        foldWith r (mkExpr w (\m -> operation m >> exRun e m >>= \v -> castValue (Just m) v w)) {exConstant = exConstant e, exNode = NAdmitted "cast" [e]}
      _ -> pure e
    pure (e', TField ("f" ++ show (i + 1)) (fromMaybe (exType e) wanted) False)
  let ty = if named then fromMaybe (tRecord []) context else tRecord (map snd parts)
      es = map fst parts
  pure
    (mkExpr ty $ \m -> do
        operation m
        vs <- forM (zip es (tFields ty)) $ \(e, f) -> do
          v <- exRun e m
          castValue (Just m) v (fieldType f)
        pure (vRow ty vs))
      -- a row constructor is never folded (composites are outside the fold domain): one node
      {exConstant = all exConstant es, exNode = NAdmitted "row" es}

isStringLit :: Expr -> Bool
isStringLit e = case e of
  Lit LString _ -> True
  Cast x _ -> isStringLit x
  Paren x -> isStringLit x
  _ -> False

-- | (expr).field over a composite value.
fieldSelect :: Resolver -> Expr -> Maybe Name -> IO Expression
fieldSelect r base name = do
  b <- resolve r base Nothing
  unless (tKind (exType b) `elem` [KComposite, KRecord]) $ throwIO (sqlError "42809" "column notation .field applied to a type that is not a composite type")
  case name of
    Nothing -> throwIO (featureNotSupported "row expansion (.*) is not allowed here")
    Just n -> case lookup n (zip (map fieldName (tFields (exType b))) [0 :: Int ..]) of
      Nothing -> throwIO (undefinedColumn ("column \"" ++ n ++ "\" not found in data type " ++ typeName (exType b)))
      Just i -> do
        let ty = fieldType (tFields (exType b) !! i)
        pure
          (mkExpr ty $ \m -> do
              operation m
              v <- exRun b m
              pure (if isNull v then nullOf ty else rowOf v !! i))
            {exConstant = exConstant b}

-- | The value list of an uncorrelated membership subquery that has not folded: a scan reading it
-- widens the disjunct to every key ('Jed.Access.canonicalSet').
unfoldedArray :: SqlType -> Expression
unfoldedArray t = (mkExpr t (\_ -> pure (nullOf t))) {exNode = NCall "$unfolded" []}

-- Nested WITH bindings are local to a run of their owning body. Keep
-- independent subqueries eligible for first-use folding (cte.md §7).
readsLocalCte :: QCtx -> Statement -> Bool
readsLocalCte ctx st = any (\(name, d) -> cdLocal d && refsInStatement name st > 0) (M.toList (qcCtes ctx))

-- | ARRAY(subquery): the single column over every row (uncorrelated: an initplan).
arraySubquery :: QCtx -> Resolver -> Statement -> IO Expression
arraySubquery ctx r st = do
  corrRef <- newIORef False
  let r' = r {rOnCorrelated = writeIORef corrRef True >> rOnCorrelated r}
  bctx <- bodyCtx ctx r'
  p0 <- planStatement bctx st
  let p = p0 {plRun = \m sink -> runInits bctx m >> plRun p0 m sink}
  trulyCorrelated <- readIORef corrRef
  -- an uncorrelated subquery that runs per row still plans and estimates as one (FINDINGS.md 32/35)
  let perRowOnly = not trulyCorrelated && readsLocalCte ctx st
      correlated = trulyCorrelated || perRowOnly
  when (length (plTypes p) /= 1) $ throwIO (sqlError "42601" "subquery must return only one column")
  let item = head (plTypes p)
      t = tArray (if tKind item == KUnknown then tText else item)
      coll = if null (plColls p) then collNone else collAsColumn (head (plColls p))
      subNode = NSub trulyCorrelated (maybe 0 (estCost . enEst) (plExplain p)) []
      build [] = pure (vArray t arrayEmpty)
      build rows
        | tKind item == KArray = do
            let values = map head rows
            checkArrayInput Nothing (head values)
            mapM_ (checkArrayInput (Just (head values))) (tail values)
            pure (stackArrayValues t values)
        | otherwise = pure (vArray t (arrayVector (map head rows)))
  if correlated
    then pure . (\e -> e {exColl = coll, exNode = subNode}) . mkExpr t $ \m -> do
      rows <- collectPlan p m
      result <- build rows
      releaseRows m "subquery result" rows
      operation m
      pure result
    else do
      once <- initOnce ctx (\m -> collectPlan p m >>= build)
      pure (mkConst t once) {exColl = coll, exNode = subNode}

-- ARRAY(query) and array_agg(anyarray) share the ordered shape
-- checks in aggregates.md §23. The outer dimension is always one-based.
checkArrayInput :: Maybe Value -> Value -> IO ()
checkArrayInput first v
  | isNull v = throwIO (sqlError "22004" "cannot accumulate null arrays")
  | Just ref <- first =
      let a = arrOf ref
       in unless (arrDims a == dims && arrLower a == arrLower (arrOf v)) $
            throwIO (sqlError "2202E" "cannot accumulate arrays of different dimensionality")
  | null dims = throwIO (sqlError "2202E" "cannot accumulate empty arrays")
  | length dims >= 6 = throwIO (sqlError "54000" "number of array dimensions exceeds the maximum allowed")
  | otherwise = pure ()
  where
    dims = arrDims (arrOf v)

stackArrayValues :: SqlType -> [Value] -> Value
stackArrayValues t [] = vArray t arrayEmpty
stackArrayValues t vs@(v : _) =
  let a = arrOf v
   in vArray t (SqlArr (length vs : arrDims a) (1 : arrLower a) (concatMap (arrElems . arrOf) vs))

-- | x op ANY/ALL(SELECT …) (array-functions.md §11.6): the same fold over the result rows.
quantSubquery :: QCtx -> Resolver -> String -> Expr -> String -> Statement -> IO Expression
quantSubquery ctx r op lhs quant st = do
  corrRef <- newIORef False
  let r' = r {rOnCorrelated = writeIORef corrRef True >> rOnCorrelated r}
  bctx <- bodyCtx ctx r'
  p0 <- planStatement bctx st
  let p = p0 {plRun = \m sink -> runInits bctx m >> plRun p0 m sink}
  trulyCorrelated <- readIORef corrRef
  -- an uncorrelated subquery that runs per row still plans and estimates as one (FINDINGS.md 32/35)
  let perRowOnly = not trulyCorrelated && readsLocalCte ctx st
      correlated = trulyCorrelated || perRowOnly
  when (length (plTypes p) /= 1) $ throwIO (sqlError "42601" "subquery has too many columns")
  x <- resolve r lhs (Just (head (plTypes p)))
  case compatible (exType x) (head (plTypes p)) of
    Left _ -> throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op ++ " " ++ typeName (head (plTypes p))))
    Right _ -> pure ()
  -- an ordering quantifier compares under the left operand and subquery column's collation
  coll <- throwR (collComparison (exColl x) (collAsColumn (if null (plColls p) then collNone else head (plColls p))) >>= collRequire)
  collation <- throwR (envCollationM (qcMeter ctx) coll)
  let fold m rows = do
        xv <- exRun x m
        quantFold m (if op `elem` ["=", "<>", "!="] then compareM m else collatedCompare m collation) op (quant == "all") xv (map head rows)
  if correlated
    then pure . (\e -> if perRowOnly && op == "=" && quant == "any" then e {exNode = NInSub (maybe 0 (estCost . enEst) (plExplain p)) x (unfoldedArray (tArray (head (plTypes p))))} else e) . mkExpr tBool $ \m -> do
      operation m
      rows <- collectPlan p m
      r <- fold m rows
      releaseRows m "subquery result" rows
      pure r
    else do
      rowsOnce <- initOnce ctx (collectPlan p)
      let valuesArr = mkExpr (tArray (head (plTypes p))) $ \m -> do
            rows <- rowsOnce m
            pure (vArray (tArray (head (plTypes p))) (if null rows then arrayEmpty else arrayVector (map head rows)))
          planCost = maybe 0 (estCost . enEst) (plExplain p)
          node = if op == "=" && quant == "any" then NInSub planCost x valuesArr else NSub False planCost [x, constExpr (nullOf (head (plTypes p)))]
      -- the subquery runs before the left operand is evaluated (grammar.md §26)
      pure . (\e -> e {exNode = node}) . mkExpr tBool $ \m -> do
        rows <- rowsOnce m
        operation m
        fold m rows

-- Row-valued subqueries (grammar.md §26) ----------------------------------------------------------

-- | Plan a row-valued body: exactly as many columns as the row constructor has fields (42601).
rowBody :: QCtx -> Resolver -> Expr -> Statement -> IO (Plan, Bool, Expression)
rowBody ctx r lhs st = do
  corrRef <- newIORef False
  let r' = r {rOnCorrelated = writeIORef corrRef True >> rOnCorrelated r}
      n = case lhs of
        RowCtor vs -> length vs
        _ -> 1
  bctx <- bodyCtx ctx r'
  p0 <- planStatement bctx st
  let p = p0 {plRun = \m sink -> runInits bctx m >> plRun p0 m sink}
  trulyCorrelated <- readIORef corrRef
  -- an uncorrelated subquery that runs per row still plans and estimates as one (FINDINGS.md 32/35)
  let perRowOnly = not trulyCorrelated && readsLocalCte ctx st
      correlated = trulyCorrelated || perRowOnly
  when (length (plTypes p) < n) $ throwIO (sqlError "42601" "subquery has too few columns")
  when (length (plTypes p) > n) $ throwIO (sqlError "42601" "subquery has too many columns")
  x <- resolve r lhs Nothing
  pure (p, correlated, x)

-- | The body's anonymous composite type (fields f1…fN over the column types).
bodyRecord :: Plan -> SqlType
bodyRecord p = tRecord [TField ("f" ++ show i) t False | (i, t) <- zip [1 :: Int ..] (plTypes p)]

-- | Run the body once (uncorrelated: an initplan) or per evaluation (correlated).
rowBodyRows :: QCtx -> Plan -> Bool -> IO (Meter -> IO [[Value]])
rowBodyRows ctx p correlated
  | correlated = pure (\m -> collectPlan p m)
  | otherwise = initOnce ctx (collectPlan p)

-- | row op (SELECT …): the one body row compares under the row-constructor 3VL; zero rows is NULL.
rowComparison :: QCtx -> Resolver -> String -> Expr -> Statement -> IO Expression
rowComparison ctx r op0 lhs st = do
  (p, correlated, x) <- rowBody ctx r lhs st
  either (\_ -> throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op0 ++ " record"))) pure (compatible (exType x) (bodyRecord p))
  rowsOf <- rowBodyRows ctx p correlated
  let op = if op0 == "!=" then "<>" else op0
  pure . (\e -> e {exNode = NSub correlated (maybe 0 (estCost . enEst) (plExplain p)) [x]}) . mkExpr tBool $ \m -> do
    operation m
    xv <- exRun x m
    rows <- rowsOf m
    when correlated (charge m costOperatorEval)
    case rows of
      [] -> pure (nullOf tBool)
      [row] -> if isNull xv then pure (nullOf tBool) else compositeSqlCompare m op (rowOf xv) row
      _ -> throwIO (sqlError "21000" "more than one row returned by a subquery used as an expression")

-- | row [NOT] IN (SELECT …): TRUE on an equal body row, else NULL if any comparison was NULL.
rowMembership :: QCtx -> Resolver -> Expr -> Statement -> Bool -> IO Expression
rowMembership ctx r lhs st neg = do
  (p, correlated, x) <- rowBody ctx r lhs st
  either (\_ -> throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " = record"))) pure (compatible (exType x) (bodyRecord p))
  rowsOf <- rowBodyRows ctx p correlated
  pure . (\e -> e {exNode = NSub correlated (maybe 0 (estCost . enEst) (plExplain p)) [x]}) . mkExpr tBool $ \m -> do
    operation m
    rows <- rowsOf m
    xv <- exRun x m
    let go matched unknown [] = pure (if matched then vBool (not neg) else if unknown then nullOf tBool else vBool neg)
        go matched unknown (row : rest) = do
          operation m
          v <- if isNull xv then pure (nullOf tBool) else compositeSqlCompare m "=" (rowOf xv) row
          if isNull v then go matched True rest else go (matched || boolOf v) unknown rest
    go False False rows

-- | row op ANY | ALL (SELECT …): the per-row comparison is the row-constructor 3VL.
rowQuantified :: QCtx -> Resolver -> String -> Expr -> String -> Statement -> IO Expression
rowQuantified ctx r op0 lhs quant st = do
  (p, correlated, x) <- rowBody ctx r lhs st
  either (\_ -> throwIO (undefinedFunction ("operator does not exist: " ++ typeName (exType x) ++ " " ++ op0 ++ " record"))) pure (compatible (exType x) (bodyRecord p))
  rowsOf <- rowBodyRows ctx p correlated
  let op = if op0 == "!=" then "<>" else op0
      isAll = quant == "all"
  pure . (\e -> e {exNode = NSub correlated (maybe 0 (estCost . enEst) (plExplain p)) [x]}) . mkExpr tBool $ \m -> do
    operation m
    rows <- rowsOf m
    xv <- exRun x m
    let go unknown [] = pure (if unknown then nullOf tBool else vBool isAll)
        go unknown (row : rest) = do
          operation m
          v <- if isNull xv then pure (nullOf tBool) else compositeSqlCompare m op (rowOf xv) row
          if isNull v then go True rest else if boolOf v /= isAll then pure (vBool (boolOf v)) else go unknown rest
    go False rows

-- | A nested query's context: its resolver's outer scope is the referencing resolver.
nestedCtx :: QCtx -> Resolver -> QCtx
nestedCtx ctx r = ctx {qcOuter = Just r}

-- | Uncorrelated subqueries fold once at plan setup (an initplan); correlated ones run per
-- evaluation and charge their node afterwards (cost.md §3 "Subqueries").
subqueryExpr :: QCtx -> Resolver -> Statement -> Bool -> IO Expression
subqueryExpr ctx r st isExists = do
  corrRef <- newIORef False
  let r' = r {rOnCorrelated = writeIORef corrRef True >> rOnCorrelated r}
  bctx <- bodyCtx ctx r'
  p0 <- planStatement bctx st
  let p = p0 {plRun = \m sink -> runInits bctx m >> plRun p0 m sink}
  trulyCorrelated <- readIORef corrRef
  -- an uncorrelated subquery that runs per row still plans and estimates as one (FINDINGS.md 32/35)
  let perRowOnly = not trulyCorrelated && readsLocalCte ctx st
      correlated = trulyCorrelated || perRowOnly
  unless isExists $ when (length (plTypes p) /= 1) $ throwIO (sqlError "42601" "subquery must return only one column")
  let t = if isExists then tBool else head (plTypes p)
      coll = if isExists || null (plColls p) then collNone else collAsColumn (head (plColls p))
      consume rows
        | isExists = pure (vBool (not (null rows)))
        | otherwise = case rows of
            [] -> pure (nullOf t)
            [row] -> pure (head row)
            _ -> throwIO (sqlError "21000" "more than one row returned by a subquery used as an expression")
  let subNode = NSub trulyCorrelated (maybe 0 (estCost . enEst) (plExplain p)) []
  if correlated
    then pure . (\e -> e {exColl = coll, exNode = subNode}) . mkExpr t $ \m -> do
      rows <- collectPlan p m
      v <- consume rows
      releaseRows m "subquery result" rows
      charge m costOperatorEval
      pure v
    else do
      once <- initOnce ctx (\m -> collectPlan p m >>= consume)
      pure (mkConst t once) {exColl = coll, exNode = subNode}

membershipExpr :: QCtx -> Resolver -> Expr -> Statement -> Bool -> IO Expression
membershipExpr ctx r subj st neg = do
  corrRef <- newIORef False
  let r' = r {rOnCorrelated = writeIORef corrRef True >> rOnCorrelated r}
  bctx <- bodyCtx ctx r'
  p0 <- planStatement bctx st
  let p = p0 {plRun = \m sink -> runInits bctx m >> plRun p0 m sink}
  trulyCorrelated <- readIORef corrRef
  -- an uncorrelated subquery that runs per row still plans and estimates as one (FINDINGS.md 32/35)
  let perRowOnly = not trulyCorrelated && readsLocalCte ctx st
      correlated = trulyCorrelated || perRowOnly
  when (length (plTypes p) /= 1) $ throwIO (sqlError "42601" "subquery has too many columns")
  s <- resolve r subj (Just (head (plTypes p)))
  either throwIO pure (compatible (exType s) (head (plTypes p)))
  -- IN compares under the subject and subquery column's collation: a conflict is 42P22
  _ <- throwR (collComparison (exColl s) (collAsColumn (if null (plColls p) then collNone else head (plColls p))) >>= collRequire)
  let member m rows = do
        unless correlated (operation m)
        sv <- exRun s m
        let go matched unknown [] = pure (if matched then vBool (not neg) else if unknown then nullOf tBool else vBool neg)
            go matched unknown (row : rest) = do
              operation m
              let v = head row
              if isNull sv || isNull v
                then go matched True rest
                else do
                  -- the membership charges decimal_work per element, never varlen_compare (cost.md
                  -- "Subqueries": the folded value-list membership it stands for)
                  o <- case (vDatum sv, vDatum v) of
                    (DText _, DText _) -> pure (compareValues sv v)
                    (DBytes _, DBytes _) -> pure (compareValues sv v)
                    _ -> compareM m sv v
                  go (matched || o == EQ) unknown rest
        go False False rows
  -- the trailing typed NULL marks the subquery's element type (no nodes, no cost) for the lane's
  -- safe-to-discard check (cost.md §6.1)
  let subNode = NSub trulyCorrelated (maybe 0 (estCost . enEst) (plExplain p)) [s, constExpr (nullOf (head (plTypes p)))]
      -- a per-row IN keeps the folded form's shape: its set has no values when the scan opens, so
      -- the disjunct widens to every key (cost.md §3)
      node
        | perRowOnly && not neg = NInSub (maybe 0 (estCost . enEst) (plExplain p)) s (unfoldedArray (tArray (head (plTypes p))))
        | otherwise = subNode
  if correlated
    then pure . (\e -> e {exNode = node}) . mkExpr tBool $ \m -> do
      operation m
      rows <- collectPlan p m
      r <- member m rows
      releaseRows m "subquery result" rows
      pure r
    else do
      rowsOnce <- initOnce ctx (collectPlan p)
      -- the run values as an array: an IN (SELECT …) bound is a point per value (cost.md §3)
      let valuesArr = mkExpr (tArray (head (plTypes p))) $ \m -> do
            rows <- rowsOnce m
            pure (vArray (tArray (head (plTypes p))) (if null rows then arrayEmpty else arrayVector (map head rows)))
          node = if neg then NNotInSub (maybe 0 (estCost . enEst) (plExplain p)) s (constExpr (nullOf (head (plTypes p)))) else NInSub (maybe 0 (estCost . enEst) (plExplain p)) s valuesArr
      -- the subquery runs before the subject is evaluated (grammar.md §26)
      pure . (\e -> e {exNode = node}) . mkExpr tBool $ \m -> do
        rows <- rowsOnce m
        member m rows

-- Storage helpers --------------------------------------------------------------------------------

-- | A row's storage key: the primary-key slots, or the 8-byte synthetic rowid.
storageKey :: Table -> [Value] -> Integer -> Result B.ByteString
storageKey t vals rowid
  | null (tblPrimaryKey t) = Right (B.pack [fromIntegral (((rowid + 2 ^ (63 :: Int)) `div` (256 ^ i)) `mod` 256) | i <- [7, 6 .. 0 :: Int]])
  | otherwise = B.concat <$> mapM (\o -> collateKey (colCollation (tblColumns t !! o)) (vals !! o) >>= encodeKey) (tblPrimaryKey t)

tableRowValues :: Table -> Entry -> IO [Value]
tableRowValues t e =
  -- each value decodes when read (a column a statement never reads is never decoded, so a corrupt
  -- stored value is XX001 only when touched — storage.md §6)
  if any ((== -1) . cFirstPage) (rowCells (eRow e))
    -- a loaded image's leaf that did not decode (Jed.ImageLoad): reading it is XX001
    then throwIO (sqlError "XX001" "a B-tree leaf does not match its table's layout")
    else pure [relabelTo (colType c) (either throw id (cellValue cell)) | (c, cell) <- zip (tblColumns t) (rowCells (eRow e))]
  where
    relabelTo ty v = v {vType = ty}

-- | Coerce an expression to a target column type in assignment mode (types.md §5).
-- | An assignment, VALUES slot or DEFAULT resolved with plan-time folding on (planner.md §3.7).
resolveAssignmentFolded :: Resolver -> Expr -> SqlType -> IO Expression
resolveAssignmentFolded r syntax target = do
  old <- readIORef (rFold r)
  writeIORef (rFold r) True
  x <- resolveAssignment r syntax target `catch` \(err :: SqlError) -> writeIORef (rFold r) old >> throwIO err
  writeIORef (rFold r) old
  pure x

resolveAssignment :: Resolver -> Expr -> SqlType -> IO Expression
resolveAssignment r syntax target
  | hasHostTypmod target = do
      -- a store applies the host typmods it writes to (host-types.md §2.5): explicit false, one
      -- operator_eval per call, whatever the value came from
      e <- resolveAssignment' r syntax (stripHostTypmods target)
      pure (mkExpr target (\m -> exRun e m >>= applyTypmods (Just m) False target)) {exNode = exNode e, exSpell = exSpell e}
  | otherwise = resolveAssignment' r syntax target

resolveAssignment' :: Resolver -> Expr -> SqlType -> IO Expression
resolveAssignment' r syntax target = do
  let unwrapped = unwrap syntax
      -- an array whose elements are length-limited text reads its input unbounded, then applies
      -- the assignment length rule per element (array.md §13)
      lenArray = tKind target == KArray && maybe False (\et -> tKind et `elem` [KText, KBpchar] && tMaxLength et >= 0) (tElement target)
      context
        | isComposite target && not (isRowOrLit unwrapped) = Nothing
        | lenArray = Just (tArray (withoutModifiers (fromMaybe tText (tElement target))))
        | otherwise = Just target
  case unwrapped of
    Lit LString _ | isInteger target || tKind target == KDecimal || tKind target == KBool -> throwIO (typeMismatch ("column is of type " ++ typeName target ++ " but expression is of type text"))
    _ -> pure ()
  src <- case unwrapped of
    Lit LString t | isFloat target -> constExpr <$> literalValue Nothing t target
    _ -> resolve r syntax context
  let st = exType src
  hostStore <- hostAssignment r src target
  case hostStore of
    Just e -> pure e
    Nothing -> plainAssignment r src target

-- | A store into or from a host type (host-types.md §5.2): the same type, or a registered
-- assignment or implicit cast; any other pair is 42804.
hostAssignment :: Resolver -> Expression -> SqlType -> IO (Maybe Expression)
hostAssignment r src target
  | not (hostish target || hostish st) = pure Nothing
  | tKind st == KUnknown = pure Nothing
  | withoutModifiers st == withoutModifiers target = pure Nothing
  | Just c <- hostCastBetween (hostRegistry r) (base st) (base target), hcContext c /= CcExplicit, tKind st /= KArray = Just <$> hostCall r (hcFunc c) [src]
  | tKind st == KArray && tKind target == KArray, Just c <- hostCastBetween (hostRegistry r) (base st) (base target), hcContext c /= CcExplicit = do
      -- an array stores element-wise through the cast (host-types.md §5.1)
      let f = hcFunc c
      pure . Just $ (mkExpr target $ \m -> do
        v <- exRun src m
        case vDatum v of
          DArray a -> do
            es <- forM (arrElems a) $ \x -> if isNull x then pure (nullOf (base target)) else do
              chargeN m (fromIntegral (hfCost f))
              either (\(cd, msg) -> throwIO (sqlError cd msg)) pure (hfKernel f [x])
            pure (Value target (DArray a {arrElems = es}))
          _ -> pure (nullOf target)) {exConstant = exConstant src}
  | otherwise = throwIO (typeMismatch ("column is of type " ++ typeName target ++ " but expression is of type " ++ typeName st))
  where
    st = exType src
    base t = if tKind t == KArray then fromMaybe tUnknown (tElement t) else t
    hostish t = isHost (base t)

plainAssignment :: Resolver -> Expression -> SqlType -> IO Expression
plainAssignment _ src target = do
  let st = exType src
  when (isComposite target && tKind st == KRecord) $ throwIO (sqlError "42846" "cannot cast type record")
  let accepts a b
        | tKind a == KUnknown || withoutModifiers a == withoutModifiers b = True
        | tKind a == KArray && tKind b == KArray, Just x <- tElement a, Just y <- tElement b = accepts x y
        | isComposite a || isComposite b || tKind a `elem` [KEnum, KRange] = False
        | otherwise = any (\(f, t, mode, _, _) -> f == kindId (tKind a) && t == kindId (tKind b) && mode /= "explicit") castFacts
  unless (accepts st target)
    $ throwIO (typeMismatch ("column is of type " ++ typeName target ++ " but expression is of type " ++ typeName st))
  pure
    (mkExpr target $ \m -> do
        v0 <- exRun src m
        assignValue target v0)
      {exConstant = exConstant src}

isRowOrLit :: Expr -> Bool
isRowOrLit e = case e of
  RowCtor _ -> True
  Lit _ _ -> True
  Param _ -> True
  _ -> False

-- Relations --------------------------------------------------------------------------------------

-- | A FROM relation: bindings plus a producer that fills its slot range of the shared frame.
data Rel = Rel
  { relBindings :: [Binding]
  , relRun :: Meter -> ([Value] -> IO Bool) -> IO ()
  , relTable :: Maybe (Table, Maybe Name) -- ^ a base table (for access paths)
  , relLabels :: [Name] -- ^ visible labels (duplicate check)
  , relNode :: Maybe ENode -- ^ a produced relation's body plan estimate (EXPLAIN child)
  , relTouched :: IS.IntSet -- ^ columns a multi-relation FROM's ON clauses read
  }

-- | Plan one FROM item. Base tables scan in storage-key order.
planFrom :: QCtx -> From -> IO Rel
planFrom ctx from = case from of
  FTable qn alias cols -> do
    let name = last qn
    case M.lookup name (qcCtes ctx) of
      Just cte | length qn == 1, null (cdNames cte) -> throwIO (featureNotSupported ("WITH query \"" ++ name ++ "\" does not have a RETURNING clause"))
      Just cte | length qn == 1 -> do
        let label = fromMaybe name alias
            names = cdNames cte ++ []
            names' = cols ++ drop (length cols) names
        when (length cols > length names) $ throwIO (sqlError "42P10" "table has fewer columns than aliases specified")
        let hiddenFrom = length names' - cdStarHidden cte
            bs = [(binding [label] n t) {bColl = collAsColumn c, bStarHidden = i >= hiddenFrom} | (i, n, t, c) <- zip4 [0 :: Int ..] names' (cdTypes cte) (cdColls cte)]
        let refNode = fmap (\b -> let r' = eRows (enEst b) in leafNode ("CTE Scan " ++ name) "-" (Est r' r' noUnits {uOther = satMul r' costCteScanRow})) (plExplain (cdPlan cte))
        pure (Rel bs (\m sink -> runCte cte m sink) Nothing [label] refNode IS.empty)
        
      _ | [db, _] <- qn, db `notElem` ["main", "temp"], db `notElem` snAttached (qcSnapshot ctx) -> throwIO (undefinedTable ("database \"" ++ db ++ "\" is not attached"))
      _ | Just cat <- catalogRelation name -> do
            let temp = take 1 qn == ["temp"] && length qn > 1
                attached = case qn of
                  [db, _] | db `notElem` ["main", "temp"] -> Just db
                  _ -> Nothing
                domain = case attached of
                  Just db -> projectDb db (qcSnapshot ctx)
                  Nothing -> (if temp then tempDomain else mainDomain) (qcSnapshot ctx)
            -- the qualifier picks the database: temp lists only the temp domain, main (or none) the rest
            rowsAct <- cat ctx {qcSnapshot = domain, qcCatalogBase = Just (qcSnapshot ctx)}
            let label = fromMaybe name alias
                colsDef = catalogColumns name
                names = cols ++ drop (length cols) (map fst colsDef)
            when (length cols > length colsDef) $ throwIO (sqlError "42P10" "table has fewer columns than aliases specified")
            rows0 <- rowsAct
            let n = fromIntegral (length rows0)
                est = Est n n noUnits {uOther = n}
                node = leafNode ("Catalog Scan " ++ name) ("db=" ++ fromMaybe (if temp then "temp" else "main") attached) est
                run m sink = do
                  let go [] = pure ()
                      go (row : rest) = do
                        chargeN m costGeneratedRow
                        guard m
                        continue <- sink row
                        when continue (go rest)
                  go rows0
            pure (Rel [binding [label] nm ty | (nm, (_, ty)) <- zip names colsDef] run Nothing [label] (Just node) IS.empty)
      -- a table of an attached database, reached only by its qualifier (attached-databases.md §3)
      _ | [db, _] <- qn, db `notElem` ["main", "temp"] -> case lookupTable (qcSnapshot ctx) (attachKey db name) of
          Just t -> do
            let label = fromMaybe name alias
            when (length cols > length (tblColumns t)) $ throwIO (sqlError "42P10" "table has fewer columns than aliases specified")
            let names = cols ++ drop (length cols) (map colName (tblColumns t))
                bs = [b {bName = n} | (b, n) <- zip (tableBindings t (Just label)) names]
            pure (Rel bs (scanTable t) (Just (t, alias)) [label] Nothing IS.empty)
          Nothing -> throwIO (undefinedTable ("relation \"" ++ intercalate "." qn ++ "\" does not exist"))
      _ -> case lookupTable (qcSnapshot ctx) name of
        Just t | (take 1 qn == ["temp"] && length qn > 1 && not (tblTemp t)) || (take 1 qn == ["main"] && length qn > 1 && tblTemp t) ->
          throwIO (undefinedTable ("relation \"" ++ intercalate "." qn ++ "\" does not exist"))
        Just t0 -> do
          -- a materialized view reads its table half; what a reader depends on is the view (§5)
          recordDep ctx (if isMatview (qcSnapshot ctx) name then 1 else 0) name
          -- a version-skewed table's indexes are never seeked (collation.md §12)
          -- nor is an index whose stored definition did not parse (unparsable-definitions.md §3.4)
          let t1 = t0 {tblIndexes = [ix | ix <- tblIndexes t0, ixName ix `notElem` map fst (unparsedIndexes t0)]}
              t = if name `elem` snSkewed (qcSnapshot ctx) then t1 {tblIndexes = []} else t1
          let label = fromMaybe name alias
          when (length cols > length (tblColumns t)) $ throwIO (sqlError "42P10" "table has fewer columns than aliases specified")
          let names = cols ++ drop (length cols) (map colName (tblColumns t))
              bs = [b {bName = n} | (b, n) <- zip (tableBindings t (Just label)) names]
          pure (Rel bs (scanTable t) (Just (t, alias)) [label] Nothing IS.empty)
        Nothing -> case M.lookup name (snViews (qcSnapshot ctx)) of
          Just v | length qn > 1 && (head qn == "temp") /= viewTemp (qcSnapshot ctx) v ->
            throwIO (undefinedTable ("relation \"" ++ intercalate "." qn ++ "\" does not exist"))
          Just v -> do
            recordDep ctx 1 name
            unless (qcInView ctx) $ checkViewDepth ctx name >> checkViewExpansions (qcSnapshot ctx) name
            -- re-validation traces only the dependent's own bindings, not a referenced view's body
            let mm = qcMeter ctx
            saved <- readIORef (mBindTrace mm)
            writeIORef (mBindTrace mm) Nothing
            p <- planStatement ctx {qcCtes = M.empty, qcOuter = Nothing, qcInView = True, qcNested = True} (viewQuery v) `finallyIO` writeIORef (mBindTrace mm) saved
            let label = fromMaybe name alias
                n = length (viewColumns v)
                names0 = map vcName (viewColumns v)
                names = cols ++ drop (length cols) names0
            when (length cols > n) $ throwIO (sqlError "42P10" "view has fewer columns than aliases specified")
            -- a frozen star list: columns added to a base table later stay out of the view
            let run m sink = plRun p m (\row -> sink (take n row))
            -- a whole-row reference keeps the view's own column names as its fields
            pure (Rel [(binding [label] nm t') {bColl = collAsColumn c, bWholeName = orig} | (nm, orig, t', c) <- zip4 names names0 (take n (plTypes p)) (plColls p)] run Nothing [label] (plExplain p) IS.empty)
          Nothing -> throwIO (undefinedTable ("relation \"" ++ name ++ "\" does not exist"))
  FDerived st alias cols lat -> do
    -- a view reference converted to take a pushed conjunct plans with the view's own scope
    let viewBody = alias >>= \a -> lookup a (qcViewBodies ctx)
    p <- case viewBody of
      Just vname -> do
        recordDep ctx 1 vname
        unless (qcInView ctx) $ checkViewDepth ctx vname >> checkViewExpansions (qcSnapshot ctx) vname
        let mm = qcMeter ctx
        saved <- readIORef (mBindTrace mm)
        writeIORef (mBindTrace mm) Nothing
        planStatement ctx {qcCtes = M.empty, qcOuter = Nothing, qcViewBodies = [], qcInView = True, qcNested = True} st `finallyIO` writeIORef (mBindTrace mm) saved
      -- a derived body's uncorrelated subqueries fold once, when the body's block is first set up
      -- (cost.md §3)
      Nothing -> do
        setups <- newIORef []
        let dctx = ctx {qcInits = setups, qcNested = True}
        planStatement dctx st
    when (length cols > length (plNames p)) $ throwIO (sqlError "42P10" "table has fewer columns than aliases specified")
    let names = cols ++ drop (length cols) (plNames p)
        q = maybe [] pure alias
    -- a bare VALUES body is the Values relation itself: no projection of its own (cost.md §3)
    (run, node) <- case st of
      SValues rows [] Nothing Nothing -> do
        (_, _, ops, r) <- planValuesRel ctx rows
        probe <- newProbe
        let k = fromIntegral (length rows)
        pure (staged (Just probe) r, Just ((leafNode "Values" ("rows=" ++ show k) (Est k k noUnits {uProduced = k, uOps = ops})) {enProbe = Just probe}))
      _ -> pure (plRun p, plExplain p)
    -- a converted view reference keeps the view's own column names as its whole-row fields
    let wholeNames = case viewBody >>= \vn -> M.lookup vn (snViews (qcSnapshot ctx)) of
          Just v -> map vcName (viewColumns v) ++ drop (length (viewColumns v)) names
          Nothing -> names
    pure (Rel [(binding q n t) {bColl = collAsColumn c, bQualifiedOnly = False, bWholeName = wn} | (n, wn, t, c) <- zip4 names wholeNames (plTypes p) (plColls p)] run Nothing (maybe [] pure alias) node IS.empty)
  FJoin l r kind on using natural -> planJoin ctx l r kind on using natural
  FGrouped inner alias cols -> do
    rel <- planFrom ctx inner
    case alias of
      Nothing -> pure rel
      Just a -> do
        -- an aliased join is a derived table over its visible columns: a USING/NATURAL copy
        -- hidden from bare lookup is not one of its columns
        let bs0 = relBindings rel
            hidden b = bQualifiedOnly b && any (\x -> not (bQualifiedOnly x) && bName x == bName b) bs0
            visible = [b | b <- bs0, not (hidden b)]
            names = cols ++ drop (length cols) (map bName visible)
            rename = M.fromList (zip [i | (i, b) <- zip [0 :: Int ..] bs0, not (hidden b)] names)
        pure rel {relBindings = [if hidden b then b {bQualifier = ["$hidden" ++ show i]} else b {bQualifier = [a], bName = rename M.! i, bQualifiedOnly = False} | (i, b) <- zip [0 ..] bs0], relLabels = [a], relTable = Nothing}
  FFunction fc alias cols defs _ -> do
    frame <- newFrame
    r <- newResolver (qcArgs ctx) [] frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
    (rel, _) <- planSrf r fc alias cols defs
    pure rel
  FJsonTable jt -> do
    frame <- newFrame
    r <- newResolver (qcArgs ctx) [] frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
    (rel, _) <- planJsonTable r jt
    pure rel

-- | A CTE reference: an inlined body runs in place; a materialized one runs once into its buffer and
-- each reference charges cte_scan_row per buffered row (cost.md §3).
runCte :: CteDef -> Meter -> ([Value] -> IO Bool) -> IO ()
runCte cte m sink
  | cdMaterialized cte = do
      cached <- readIORef (cdRows cte)
      rows <- case cached of
        Just rs -> pure rs
        Nothing -> do
          rs <- collectPlan (cdPlan cte) m
          writeIORef (cdRows cte) (Just rs)
          pure rs
      let go [] = pure ()
          go (row : rest) = do
            chargeN m costCteScanRow
            c <- sink row
            when c (go rest)
      go rows
  | otherwise = plRun (cdPlan cte) m sink

-- | A full scan: the page block first (nodes + touched overflow pages + decompressions), then one
-- storage_row_read per row at the top of the loop (cost.md §3).
scanTable :: Table -> Meter -> ([Value] -> IO Bool) -> IO ()
scanTable t m sink = do
  let tree = tblRows t
  chargeN m (fromIntegral (scanPageCount tree) * costPageRead)
  let go [] = pure ()
      go (e : es) = do
        chargeN m costStorageRowRead
        vs <- tableRowValues t e
        continue <- sink vs
        when continue (go es)
  go (treeEntries tree)

planJoin :: QCtx -> From -> From -> String -> Maybe Expr -> [Name] -> Bool -> IO Rel
planJoin ctx l r kind on using natural = do
  left <- planFrom ctx l
  -- a LATERAL right side sees the left side; under RIGHT / FULL that reference is 42P10
  lframe <- newFrame
  let lateralRight = hasLateral r && kind `notElem` ["right", "full"]
  right <-
    if hasLateral r
      then do
        lr0 <- newResolver (qcArgs ctx) (relBindings left) lframe (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
        let lr = lr0 {rSameLevelOuter = maybe False rFromLeft (qcOuter ctx), rFromLeft = maybe False rFromLeft (qcOuter ctx)}
        planFrom (nestedCtx ctx (if kind `elem` ["right", "full"] then lr {rForbidden = IS.fromList [0 .. length (relBindings left) - 1]} else lr)) r
      else planFrom ctx r
  let lb = relBindings left
      rb = relBindings right
      nl = length lb
      nr = length rb
  forM_ (relLabels right) $ \lab -> when (lab `elem` relLabels left) $ throwIO (sqlError "42712" ("table name \"" ++ lab ++ "\" specified more than once"))
  usingCols <-
    if natural
      then pure [n | n <- map bName lb, n `elem` map bName rb]
      else pure using
  -- FULL JOIN USING / NATURAL FULL JOIN needs a COALESCE merge: deferred (grammar.md)
  when (kind == "full" && not (null usingCols)) $ throwIO (featureNotSupported "FULL JOIN with USING or NATURAL is not supported")
  forM_ usingCols $ \c -> do
    when (c `notElem` map bName lb || c `notElem` map bName rb) $ throwIO (undefinedColumn ("column \"" ++ c ++ "\" specified in USING clause does not exist"))
    -- the merged-column machinery binds stored slots (generated-columns.md §12)
    when (any (\b -> bName b == c && isJust (bGen b)) (lb ++ rb)) $
      throwIO (featureNotSupported ("a USING or NATURAL join on virtual generated column \"" ++ c ++ "\" is not supported yet"))
  frame <- newFrame
  r0 <- newResolver (qcArgs ctx) (lb ++ rb) frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
  -- each side's own column by position: an unlabeled side has no qualifier to name it by
  let usingConds = [Binary "=" (slotOf 0 lb c) (slotOf nl rb c) | c <- usingCols]
      slotOf base bs c = case [i | (i, b) <- zip [0 :: Int ..] bs, bName b == c] of
        (i : _) -> ColName ["$slot", show (base + i)]
        [] -> ColName [c]
  cond <- case (fmap stripMovedOn on, usingConds) of
    (Just e, _) -> Just <$> resolveFoldedPredicate r0 e
    (Nothing, cs@(_ : _)) -> Just <$> resolveFoldedPredicate r0 (foldl1 (Binary "and") cs)
    _ -> pure Nothing
  forM_ cond $ \c -> when (exType c /= tBool) $ throwIO (typeMismatch "argument of JOIN/ON must be type boolean")
  mapM_ (markKeyBound ctx) cond
  let nullsL = map (nullOf . bType) lb
      nullsR = map (nullOf . bType) rb
      matches m vals = case cond of
        Nothing -> pure True
        Just c -> do
          setFrame frame vals
          v <- exRun c m
          pure (not (isNull v) && boolOf v)
      run m sink = do
        -- each input materializes once (cost.md §3 JOIN: nested loop over materialized inputs)
        lrows <- collectRel left m
        -- a LATERAL right side re-runs per left row with that row in its outer frame
        rrows0 <- if lateralRight then pure [] else collectRel right m
        let rightRows lv = if lateralRight then setFrame lframe lv >> collectRel right m else pure rrows0
        rrows <- pure rrows0
        matchedR <- newIORef IS.empty
        stopRef <- newIORef False
        let emit vals = do
              stop <- readIORef stopRef
              if stop
                then pure False
                else do
                  c <- sink vals
                  unless c (writeIORef stopRef True)
                  pure c
        forM_ lrows $ \lv -> do
          stop <- readIORef stopRef
          unless stop $ do
            anyMatch <- newIORef False
            rrowsL <- rightRows lv
            forM_ (zip [0 :: Int ..] rrowsL) $ \(j, rv) -> do
              s <- readIORef stopRef
              unless s $ do
                ok <- matches m (lv ++ rv)
                when ok $ do
                  writeIORef anyMatch True
                  modifyIORef' matchedR (IS.insert j)
                  _ <- emit (lv ++ rv)
                  pure ()
            am <- readIORef anyMatch
            when (not am && kind `elem` ["left", "full"]) $ () <$ emit (lv ++ nullsR)
        when (kind `elem` ["right", "full"]) $ do
          ms <- readIORef matchedR
          forM_ (zip [0 :: Int ..] rrows) $ \(j, rv) ->
            unless (IS.member j ms) $ () <$ emit (nullsL ++ rv)
      nullable bs = [b {bWholeNullable = True} | b <- bs]
      lb' = if kind `elem` ["right", "full"] then nullable lb else lb
      rb' = if kind `elem` ["left", "full"] then nullable rb else rb
      -- USING columns merge: hide the non-merged side's copies from bare lookup (a RIGHT join's
      -- merge is its right side)
      rbHidden = [if bName b `elem` usingCols && kind /= "right" then b {bQualifiedOnly = True} else b | b <- rb']
      lbHidden = [if bName b `elem` usingCols && kind == "right" then b {bQualifiedOnly = True} else b | b <- lb']
  let _ = (nl, nr)
  pure (Rel (lbHidden ++ rbHidden) run Nothing (relLabels left ++ relLabels right) Nothing IS.empty)

collectRel :: Rel -> Meter -> IO [[Value]]
collectRel rel m = do
  ref <- newIORef []
  relRun rel m (\row -> modifyIORef' ref (row :) >> pure True)
  reverse <$> readIORef ref

resolveFoldedPredicate :: Resolver -> Expr -> IO Expression
resolveFoldedPredicate r e = do
  old <- readIORef (rFold r)
  writeIORef (rFold r) True
  x <- filterPredicate r e
  writeIORef (rFold r) old
  pure x

-- SELECT -----------------------------------------------------------------------------------------

aggregateNames :: [String]
aggregateNames = ["count", "sum", "avg", "min", "max", "bool_and", "bool_or", "every", "string_agg", "array_agg"] ++ jsonAggregates ++ bitAggs ++ statOne ++ statTwo

-- | The JSON aggregates (json-sql-functions.md §4); the object forms take (key, value).
jsonAggregates :: [String]
jsonAggregates =
  [ p ++ base ++ sfx
  | p <- ["json", "jsonb"]
  , (base, sfxs) <- [("_agg", ["", "_strict"]), ("_object_agg", ["", "_strict", "_unique", "_unique_strict"])]
  , sfx <- sfxs
  ]

isObjectAgg :: String -> Bool
isObjectAgg n = "_object_agg" `isInfixOfL` n
  where
    isInfixOfL a b = any (\k -> take (length a) (drop k b) == a) [0 .. length b - length a]

isAggregateCall :: Expr -> Bool
isAggregateCall = isAggregateCallWith []

-- | With the environment's host aggregate names (extensibility.md §4.2.3: detection is by name).
isAggregateCallWith :: [String] -> Expr -> Bool
isAggregateCallWith hosts (Call f) = fName f `elem` aggregateNames || fName f `elem` hosts || fName f `elem` osaNames || (fWithinGroup f && fName f `elem` hypotheticalNames)
isAggregateCallWith _ _ = False

-- | Aggregate calls in an expression, outermost first, not descending into subqueries.
collectAggregates :: Expr -> [Expr]
collectAggregates = collectAggregatesWith []

collectAggregatesWith :: [String] -> Expr -> [Expr]
collectAggregatesWith hosts e
  | isAggregateCallWith hosts e = [e]
  | otherwise = case e of
      Subquery _ -> []
      Exists _ -> []
      In s vs (Just _) _ -> go s ++ concatMap go vs
      -- BETWEEN is `s >= lo AND s <= hi`: an aggregate subject is two aggregate calls, each
      -- accumulated and charged (grammar.md §21)
      Between s lo hi _ -> concatMap go [s, lo, s, hi]
      -- an inline window's keys belong to the query's grouped row (window.md §5.1)
      WindowCall _ (Just w) _ -> concatMap go (children e ++ wsPartition w ++ map oExpr (wsOrder w))
      _ -> concatMap go (children e)
  where
    go = collectAggregatesWith hosts

-- | The statement environment's host aggregate names.
hostAggs :: QCtx -> [String]
hostAggs ctx = hostAggNames (envHost (mEnv (qcMeter ctx)))

-- | A host aggregate by its spec name (`host:<index>`).
hostAggOf :: Meter -> String -> Maybe HostAgg
hostAggOf m n
  | take 5 n == "host:", [(i, "")] <- reads (drop 5 n), i >= 0, i < length aggs = Just (aggs !! i)
  | otherwise = Nothing
  where
    aggs = hrAggs (envHost (mEnv m))

-- | An aggregate's result type: the built-in aggregate first, then a host aggregate of that name and
-- argument type (extensibility.md §4.2.3 "Resolution"). The spec name is `host:<index>` for a host one.
resolveAggType :: Meter -> String -> SqlType -> IO (String, SqlType)
resolveAggType m name t = do
  builtin <- if name `elem` aggregateNames then (Right <$> aggResultType name t) `catch` (\(e :: SqlError) -> pure (Left e)) else pure (Left (undefinedFunction ("function " ++ name ++ "(" ++ typeName t ++ ") does not exist")))
  case builtin of
    Right rt -> pure (name, rt)
    Left err -> case [(i, h) | (i, h) <- zip [0 :: Int ..] (hrAggs (envHost (mEnv m))), haName h == name, [slot] <- [haArgs h], fits slot] of
      ((i, h) : _) -> pure ("host:" ++ show i, haResult h)
      [] -> throwIO err
  where
    -- the exact type, or an integer into a wider integer slot (arg-coercion.md §3)
    fits slot = withoutModifiers slot == withoutModifiers t || (isInteger t && isInteger slot && integerRank t <= integerRank slot)
    integerRank x = case tKind x of
      KI16 -> 1 :: Int
      KI32 -> 2
      _ -> 3

-- | Expand `*` and `t.*` against the FROM bindings.
expandItems :: [Binding] -> [Item] -> IO [Item]
expandItems = expandItemsIn []

-- | `*` over a FROM list with USING/NATURAL joins (grammar.md §15): join by join, a join's merged
-- columns lead (in USING order), then its left input's other columns, then its right's; each comma
-- item lays out at its own position. Nothing when no join merges (binding order applies).
starOrder :: [Binding] -> [From] -> Maybe [(Int, Bool)]
starOrder bs froms
  | not (any merges froms) = Nothing
  | any null leafSlotList = Nothing
  | otherwise = Just (snd (goList 0 froms))
  where
    leavesOf f = case f of
      FJoin l r _ _ _ _ -> leavesOf l ++ leavesOf r
      FGrouped inner Nothing _ -> leavesOf inner
      _ -> [f]
    -- each leaf's slots in FROM order; an unlabeled leaf's are the unqualified bindings after the
    -- previous leaf's (by position)
    leafSlotList =
      let step (cursor, acc) f = case labeledSlots f of
            Just ss -> (if null ss then cursor else maximum (map fst ss) + 1, acc ++ [ss])
            Nothing ->
              let width = case f of
                    FDerived st cols' _ _ | Just w <- stWidth st -> const w cols'
                    _ -> length bs
                  stWidth st = case st of
                    SSelect sl | not (any isStar (selItems sl)) -> Just (length (selItems sl))
                    SSetOp a _ _ _ -> stWidth a
                    SQueryTail i _ _ _ -> stWidth i
                    SValues (r : _) _ _ _ -> Just (length r)
                    _ -> Nothing
                  isStar it = case itemExpr it of
                    Star _ -> True
                    _ -> False
                  run = take width (takeWhile (\(_, b) -> null (bQualifier b)) (drop cursor (zip [0 ..] bs)))
               in (cursor + length run, acc ++ [[(i, False) | (i, b) <- run, not (bStarHidden b)]])
       in snd (foldl step (0 :: Int, []) (concatMap leavesOf froms))
    labeledSlots f = case f of
      FTable qn alias _ -> Just (slotsOf (fromMaybe (last qn) alias))
      FDerived _ (Just a) _ _ -> Just (slotsOf a)
      FFunction fc alias _ _ _ -> Just (slotsOf (fromMaybe (fName fc) alias))
      FGrouped _ (Just a) _ -> Just (slotsOf a)
      FDerived _ Nothing _ _ -> Nothing
      _ -> Just []
    merges f = case f of
      FJoin l r _ _ u nat -> not (null u) || nat || merges l || merges r
      FGrouped inner _ _ -> merges inner
      _ -> False
    slotsOf label = [(i, False) | (i, b) <- zip [0 ..] bs, not (null (bQualifier b)), last (bQualifier b) == label, not (bStarHidden b)]
    nameOf (i, _) = bName (bs !! i)
    goList k fs = foldl (\(k', acc) f -> let (k'', xs) = go k' f in (k'', acc ++ xs)) (k, []) fs
    -- k: the ordinal of the next leaf
    go k f = case f of
      FGrouped inner Nothing _ -> go k inner
      FJoin l r kind _ using natural ->
        let (k1, lo) = go k l
            (k2, ro) = go k1 r
            common = if natural then dedupNames [nameOf x | x <- lo, nameOf x `elem` map nameOf ro] else using
            surviving c = case if kind == "right" then filter ((== c) . nameOf) ro else filter ((== c) . nameOf) lo of
              (x : _) -> [(fst x, True)]
              [] -> []
         in (k2, concatMap surviving common ++ [x | x <- lo, nameOf x `notElem` common] ++ [x | x <- ro, nameOf x `notElem` common])
      _ -> (k + 1, if k < length leafSlotList then leafSlotList !! k else [])
    dedupNames = foldl (\acc n -> if n `elem` acc then acc else acc ++ [n]) []

expandItemsIn :: [From] -> [Binding] -> [Item] -> IO [Item]
expandItemsIn froms bs items = concat <$> mapM expand items
  where
    expand it = case itemExpr it of
      Star [] | Just order <- starOrder bs froms ->
        -- a merged column is referenced bare when that name is unambiguous in the scope
        let uniqueBare n = length [x | x <- bs, bName x == n, not (bQualifiedOnly x)] == 1
         in pure [Item (if bare && not (bQualifiedOnly b) && uniqueBare (bName b) then ColName [bName b] else slotRef i b) Nothing | (i, bare) <- order, let b = bs !! i]
      Star [] -> do
        when (null bs) $ throwIO (syntaxError "SELECT * with no tables specified is not valid")
        -- a USING / NATURAL merged column (one whose other copy is hidden) is referenced bare
        let merged b = not (bQualifiedOnly b) && any (\x -> bQualifiedOnly x && bName x == bName b && bQualifier x /= bQualifier b && not (null (bQualifier x)) && take 1 (head (bQualifier x)) /= "$") bs
        pure [if merged b then Item (ColName [bName b]) Nothing else positional i b | (i, b) <- zip [0 ..] bs, visibleStar b]
      Star q -> do
        let ms0 = [(i, b) | (i, b) <- zip [0 ..] bs, not (null (bQualifier b)), last (bQualifier b) == last q]
            ms = filter (not . bStarHidden . snd) ms0
        when (null ms0) $ throwIO (undefinedTable ("missing FROM-clause entry for table \"" ++ last q ++ "\""))
        pure [positional i b | (i, b) <- ms]
      _ -> pure [it]
    visibleStar b = not (bStarHidden b) && not (bQualifiedOnly b && bName b `elem` map bName [x | x <- bs, not (bQualifiedOnly x)])
    slotRef _ b = if null (bQualifier b) then ColName [bName b] else ColName [last (bQualifier b), bName b]
    -- a column whose qualified name is shared (an alias list `x (p, p)`) is referenced by position
    positional i b
      | length [x | x <- bs, bName x == bName b, bQualifier x == bQualifier b] > 1 = Item (ColName ["$slot", show (i :: Int)]) (Just (bName b))
      | otherwise = Item (slotRef i b) Nothing

-- | Expand a composite `(expr).*` select item into one item per field (grammar.md §8).
expandRows :: Resolver -> [Item] -> IO [Item]
expandRows r = fmap concat . mapM one
  where
    one it = case itemExpr it of
      Field base Nothing -> do
        b <- unmetered' (resolve r base Nothing)
        unless (tKind (exType b) `elem` [KComposite, KRecord]) $ throwIO (sqlError "42809" "column notation .* applied to a type that is not a composite type")
        pure [Item (Field base (Just (fieldName f))) Nothing | f <- tFields (exType b)]
      _ -> pure [it]
    unmetered' act = maybe act (\m -> unmetered m act) (rMeter r)

-- | The empty FROM: one virtual zero-column row, no scan units.
virtualRel :: Rel
virtualRel = Rel [] (\_ sink -> () <$ sink []) Nothing [] (Just (leafNode "Result" "-" (Est 1 1 noUnits))) IS.empty

planFromList :: QCtx -> [From] -> IO Rel
planFromList _ [] = pure virtualRel
planFromList ctx [f] = planFrom ctx f
planFromList ctx (f : fs) = do
  first <- planFrom ctx f
  foldM
    ( \acc g -> do
        right <- planFrom ctx g
        forM_ (relLabels right) $ \lab -> when (lab `elem` relLabels acc) $ throwIO (sqlError "42712" ("table name \"" ++ lab ++ "\" specified more than once"))
        pure
          (Rel (relBindings acc ++ relBindings right)
            (\m sink -> do
                ls <- collectRel acc m
                rs <- collectRel right m
                stopRef <- newIORef False
                forM_ ls $ \l -> forM_ rs $ \r -> do
                  s <- readIORef stopRef
                  unless s $ do
                    c <- sink (l ++ r)
                    unless c (writeIORef stopRef True))
            Nothing
            (relLabels acc ++ relLabels right)
            Nothing IS.empty)
    )
    first
    fs

constBound :: Resolver -> Maybe Expr -> IO (Maybe Expression)
constBound _ Nothing = pure Nothing
constBound r (Just e) = do
  x <- resolve r e (Just tI64)
  unless (isInteger (exType x) || tKind (exType x) == KUnknown) $ throwIO (typeMismatch "argument of LIMIT must be type bigint")
  pure (Just x)

evalBound :: Meter -> Maybe Expression -> Int64 -> String -> IO Int64
evalBound _ Nothing d _ = pure d
evalBound m (Just e) d st = do
  v <- exRun e m
  if isNull v
    then pure d
    else do
      let n = intOf v
      when (n < 0) $ throwIO (sqlError st (if st == "2201W" then "LIMIT must not be negative" else "OFFSET must not be negative"))
      pure n

planSelect :: QCtx -> Select -> IO Plan
planSelect ctx sel0 = do
  when (any fullUsing (selFrom sel0)) $ throwIO (featureNotSupported "FULL JOIN with USING or NATURAL is not supported")
  let inlinedHere = [(fromMaybe n alias, n) | FTable [n] alias _ <- concatMap fromLeaves (selFrom sel0), Just d <- [M.lookup n (qcCtes ctx)], isJust (cdInline d)]
      fromLeaves f = case f of
        FJoin l r' _ _ _ _ -> fromLeaves l ++ fromLeaves r'
        FGrouped inner _ _ -> fromLeaves inner
        other -> [other]
  (sel, viewBodies) <- if isJust (qcStars ctx) then pure (sel0, []) else pushIntoBodies ctx (inlineCtes ctx (aliasedGroupsAsDerived sel0))
  planSelectIn ctx {qcInlined = inlinedHere ++ qcInlined ctx, qcViewBodies = viewBodies ++ qcViewBodies ctx} sel

-- | An aliased parenthesized join is the derived table `(SELECT * FROM <join>) AS alias` (grammar.md
-- §15): it plans, estimates and takes pushed conjuncts like one.
aliasedGroupsAsDerived :: Select -> Select
aliasedGroupsAsDerived sel = sel {selFrom = map go (selFrom sel)}
  where
    go f = case f of
      FGrouped inner (Just a) cols | not (hasLateral inner) ->
        FDerived (SSelect (Select [Item (Star []) Nothing] Nothing [] Nothing Nothing False [] [] Nothing [] [] False) {selFrom = [go inner]}) (Just a) cols False
      FGrouped inner a cols -> FGrouped (go inner) a cols
      FJoin l r k on u n -> FJoin (go l) (go r) k on u n
      other -> other

planSelectIn :: QCtx -> Select -> IO Plan
planSelectIn ctx sel = do
  frame <- newFrame
  multi <- case flattenFrom (selFrom sel) of
    Just (leaves, edges) | length leaves >= 2 -> Just <$> planMultiFrom ctx frame leaves edges
    _ -> pure Nothing
  rel <- maybe (planFromList ctx (selFrom sel)) (\(rl, _, _, _) -> pure rl) multi
  r <- newResolver (qcArgs ctx) (relBindings rel) frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
  mapM_ (markTouched r) (IS.toList (relTouched rel))
  items <- expandItemsIn (selFrom sel) (relBindings rel) (selItems sel) >>= expandRows r
  forM_ (qcStars ctx) $ \ref -> do
    expansions <- forM [(k, it) | (k, it@(Item (Star _) _)) <- zip [0 :: Int ..] (selItems sel)] $ \(k, it) -> (,,) sel k <$> expandItemsIn (selFrom sel) (relBindings rel) [it]
    modifyIORef' ref (++ expansions)
  let names = [fromMaybe (outputName (itemExpr it)) (itemAlias it) | it <- items]
      -- a WINDOW clause entry's aggregates are computed only when a window function uses it
      usedWindows = usedWindowNames sel
      usedWindowExprs = concat [wsPartition w ++ map oExpr (wsOrder w) | (n, w) <- selWindows sel, n `elem` usedWindows]
      collectA = collectAggregatesWith (hostAggs ctx)
      aggExprsAll = concatMap (collectA . itemExpr) items ++ maybe [] collectA (selHaving sel) ++ concatMap (collectA . orderTarget) (selOrder sel) ++ concatMap collectA usedWindowExprs
      -- an ORDER BY ordinal or output name collects its item's aggregates again, as a key written
      -- out in full does (each is its own aggregate)
      orderTarget o = case oExpr o of
        Lit LInteger t | Right n <- parseIntegerLiteral t, n >= 1, n <= toInteger (length items) -> itemExpr (items !! (fromInteger n - 1))
        ColName [nm] | [i] <- [i | (i, n) <- zip [0 :: Int ..] names, n == nm] -> itemExpr (items !! i)
        e -> e
      aggExprs = aggExprsAll
      anyWindowAgg = not (null (concatMap collectA (windowClauseExprs sel)))
      hasGroupingCall e = case e of
        Call f | fName f == "grouping" -> True
        Subquery _ -> False
        Exists _ -> False
        _ -> any hasGroupingCall (children e)
      isAgg = selHasGroup sel || isJust (selHaving sel) || not (null aggExprs) || anyWindowAgg || any (hasGroupingCall . itemExpr) items
  forM_ (selWhere sel) $ \w -> unless (null (collectAggregatesWith (hostAggs ctx) w)) $ throwIO (sqlError "42803" "aggregate functions are not allowed in WHERE")
  -- parameter typing follows the spec's clause order (functions.md §9.1): a WHERE function argument
  -- sees a parameter GROUP BY, the select list or HAVING typed, which this core resolves later, so
  -- those clauses are looked at first (errors there are left to their own resolution)
  let paramArg x = case x of
        Call f -> any (\a -> case unwrap a of Param _ -> True; _ -> False) (fArgs f) || any paramArg (children x)
        _ -> any paramArg (children x)
  when (maybe False paramArg (selWhere sel) && not (null (qcArgs ctx))) $ do
    let look rank e = () <$ (try (unmetered (qcMeter ctx) (inParamClause r rank (resolve r e Nothing))) :: IO (Either SomeException Expression))
    mapM_ (look 1) (selGroup sel)
    mapM_ (look 2) [itemExpr it | it <- items, case itemExpr it of Star _ -> False; _ -> True]
    mapM_ (look 3) (selHaving sel)
  wh <- forM (selWhere sel) $ \w -> inParamClause r 4 $ do
    e <- resolveFoldedPredicate r w
    when (exType e /= tBool && tKind (exType e) /= KUnknown) $ throwIO (typeMismatch "argument of WHERE must be type boolean")
    markKeyBound ctx e
    pure e
  constR <- newResolver (qcArgs ctx) [] frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
  lim <- constBound constR (selLimit sel)
  off <- constBound constR (selOffset sel)
  joinProbes <- case multi of
    Just (_, ins, _, _) -> (,) <$> mapM (const newProbe) ins <*> mapM (const newProbe) ins
    Nothing -> pure ([], [])
  let jp = fmap (\(_, ins, preds, edges) -> prepareJoin joinProbes ins preds edges frame wh) multi
  validateWindowClause sel
  if isAgg
    then planAggregate ctx sel rel frame r items names wh jp lim off aggExprs
    else planPlain ctx sel rel frame r items names wh jp lim off

-- | The authored left-deep chain of FROM inputs and the joins introducing each later input
-- (grammar.md §15): comma items are CROSS joins; a nested right-side join is one opaque input.
flattenFrom :: [From] -> Maybe ([From], [(String, Maybe Expr, [Name], Bool)])
flattenFrom [] = Nothing
flattenFrom (f : fs) = do
  (l0, e0) <- chain f
  foldl
    ( \acc g -> do
        (ls, es) <- acc
        case g of
          FJoin {} | not (hasRightFull g) -> do
            (gl, ge) <- chain g
            pure (ls ++ gl, es ++ [("cross", Nothing, [], False)] ++ [(k ++ "@" ++ show (length ls), o, u, nat) | (k, o, u, nat) <- ge])
          -- a later comma item holding a RIGHT/FULL join is that join parenthesized (grammar.md §15)
          FJoin {} -> pure (ls ++ [FGrouped g Nothing []], es ++ [("cross", Nothing, [], False)])
          _ -> pure (ls ++ [g], es ++ [("cross", Nothing, [], False)])
    )
    (Just (l0, e0))
    fs
  where
    chain x = case x of
      FGrouped inner Nothing [] | isJoin inner && not (hasRightFull inner) -> chain inner
      FJoin l rgt kind on using natural -> do
        (ls, es) <- chain l
        let leaf = case rgt of
              FJoin {} -> FGrouped rgt Nothing []
              _ -> rgt
        pure (ls ++ [leaf], es ++ [(kind, on, using, natural)])
      _ -> Just ([x], [])
    isJoin x = case x of
      FJoin {} -> True
      _ -> False
    hasRightFull x = case x of
      FJoin l rgt kind _ _ _ -> kind `elem` ["right", "full"] || hasRightFull l || hasRightFull rgt
      _ -> False

-- | A FROM-clause set-returning function (functions.md §10, grammar.md §35): a computed relation
-- charging one generated_row per element at the source. Returns whether its arguments read a
-- sibling column (an implicitly LATERAL call).
planSrf :: Resolver -> FuncCall -> Maybe Name -> [Name] -> [ColumnDef] -> IO (Rel, Bool)
planSrf r fc alias cols defs = do
  when (fStar fc) $ () <$ resolve r (Call fc) Nothing
  let fname = fName fc
      recordFn = fname `elem` ["json_to_record", "jsonb_to_record", "json_to_recordset", "jsonb_to_recordset"]
      populateFn = fname `elem` ["json_populate_record", "jsonb_populate_record", "json_populate_recordset", "jsonb_populate_recordset"]
  -- a column-definition list belongs only to a record-returning function, which requires one
  -- (json-table.md §1)
  when (not (null defs) && not recordFn && fname /= "unnest") $ throwIO (syntaxError "a column definition list is only allowed for functions returning \"record\"")
  when (null defs && recordFn) $ throwIO (syntaxError "a column definition list is required for functions returning \"record\"")
  before <- touched r
  psrf <- pathSrf r fc
  args <- case (psrf, jsonSrfArg fname) of
    (Just (pargs, _), _) -> pure pargs
    _ | recordFn -> mapM (\a -> resolve r a (Just (if take 5 fname == "jsonb" then tJsonb else tJson))) (fArgs fc)
    _ | populateFn -> forM (zip [0 :: Int ..] (fArgs fc)) $ \(i, a) -> resolve r a (if i == 1 then Just (if take 5 fname == "jsonb" then tJsonb else tJson) else Nothing)
    (_, Just t) -> mapM (\a -> resolve r a (Just t)) (fArgs fc)
    _ -> mapM (\a -> resolve r a Nothing) (fArgs fc)
  after <- touched r
  let lateral = after /= before
  -- (output columns, whether they are declared OUT names, row generator)
  (outCols, named, gen) <- case fname of
    _ | Just (_, g) <- psrf -> pure ([(fname, tJsonb)], False, g)
    "generate_series" -> do
      (n, t, g) <- seriesGenerator args
      pure ([(n, t)], False, \m vals emit -> g m vals (\v -> emit [v]))
    "unnest" | not (null defs) -> do
      -- unnest(record[]) with a column-definition list (composite.md §13)
      when (length args /= 1) $ throwIO (syntaxError "a column definition list is only allowed for functions returning \"record\"")
      let at = exType (head args)
          et = fromMaybe tUnknown (tElement at)
      unless (tKind at == KArray && tKind et == KRecord) $
        throwIO (syntaxError (if tKind et == KComposite then "a column definition list is redundant for a function returning a named composite type" else "a column definition list is only allowed for functions returning \"record\""))
      cs <- forM defs $ \d -> (,) (cdName d) <$> resolveType r (cdType d)
      let names = map fst cs
      forM_ (zip [0 :: Int ..] names) $ \(i, n) -> when (n `elem` take i names) $ throwIO (sqlError "42701" ("column \"" ++ n ++ "\" specified more than once"))
      let fieldTs = map fieldType (tFields et)
          -- integer widths interchange; a type modifier is accepted and not enforced
          sameShape a b
            | isInteger a || isInteger b = isInteger a && isInteger b
            | tKind a == KArray && tKind b == KArray = case (tElement a, tElement b) of
                (Just x, Just y) -> sameShape x y
                _ -> False
            | tKind a /= tKind b = False
            | tKind a `elem` [KComposite, KRange, KRecord, KArray] = typeName a == typeName b
            | otherwise = True
      unless (length fieldTs == length cs && and (zipWith sameShape fieldTs (map snd cs))) $
        throwIO (sqlError "42804" "function return row and query-specified return row do not match")
      let conv m t v
            | isNull v = pure (nullOf t)
            | isInteger t = do
                let n = toInteger (intOf v)
                when (n < intMinOf t || n > intMaxOf t) $ throwIO (sqlError "22003" ("value out of range for type " ++ typeName t))
                pure v {vType = t}
            | otherwise = castValue (Just m) v t
          intMinOf t = case tKind t of
            KI16 -> -32768
            KI32 -> -2147483648
            _ -> toInteger (minBound :: Int64)
          intMaxOf t = case tKind t of
            KI16 -> 32767
            KI32 -> 2147483647
            _ -> toInteger (maxBound :: Int64)
      pure (cs, True, \m vals emit -> do
        let av = head vals
        unless (isNull av) $ do
          let go [] = pure ()
              go (e : rest) = do
                guard m
                chargeN m costGeneratedRow
                row <- if isNull e then pure [nullOf t | (_, t) <- cs] else zipWithM (\(_, t) v -> conv m t v) cs (rowOf e)
                c <- emit row
                when c (go rest)
          go (elementsOf av))
    "unnest" -> do
      when (length args /= 1) $ throwIO (undefinedFunction "function unnest does not exist")
      when (maybe False ((== KRecord) . tKind) (tElement (exType (head args)))) $
        throwIO (syntaxError "a column definition list is required for functions returning \"record\"")
      case fArgs fc of
        [Lit LWord "null"] -> throwIO (sqlError "42P18" "could not determine polymorphic type because input has type unknown")
        _ -> pure ()
      let at = exType (head args)
      unless (tKind at == KArray) $ throwIO (undefinedFunction ("function unnest(" ++ typeName at ++ ") does not exist"))
      pure ([("unnest", withoutModifiers (fromMaybe tUnknown (tElement at)))], False, \m vals emit -> unnestRows m (head vals) (\v -> emit [v]))
    _ | fname `elem` ["regexp_matches", "regexp_split_to_table"] -> do
          targs <- mapM (\a -> resolve r a (Just tText)) (fArgs fc)
          (t, g) <- regexSrf fname targs
          pure ([(fname, t)], False, \m _ emit -> do
            vals <- mapM (\a -> exRun a m) targs
            g m vals emit)
    _ | Just _ <- jsonSrfArg fname -> do
          when (length args /= 1) $ throwIO (undefinedFunction ("function " ++ fname ++ " does not exist"))
          let want = fromMaybe tJsonb (jsonSrfArg fname)
          unless (tKind (exType (head args)) == tKind want) $ throwIO (undefinedFunction ("function " ++ fname ++ "(" ++ typeName (exType (head args)) ++ ") does not exist"))
          (cs, isNamed) <- either throwIO pure (jsonSrfColumns fname)
          pure (cs, isNamed, \m vals emit -> jsonSrfRows fname m (head vals) emit)
    _ | recordFn || populateFn -> recordSrf r fname defs args
    _ -> throwIO (featureNotSupported ("table function " ++ fname ++ " is not implemented yet"))
  when (length cols > length outCols) $ throwIO (sqlError "42P10" "table has fewer columns than aliases specified")
  let label = fromMaybe fname alias
      names = case (outCols, named) of
        ([(n, _)], False) -> [case cols of (c : _) -> c; [] -> maybe n id alias]
        _ -> cols ++ drop (length cols) (map fst outCols)
      -- unnest's elements keep the array's collation (collation.md §1)
      srfColl = if fname == "unnest" && length args == 1 then collAsColumn (exColl (head args)) else collNone
      bs = [(binding [label] nm t) {bScalarFunction = not named || length outCols == 1, bColl = if collatable t then srfColl else collNone} | (nm, (_, t)) <- zip names outCols]
      rows = if fname == "generate_series" then estimateSeries args else 1000
  -- a regexp SRF's single resolved argument is the regexp call node, one operator_eval; ANALYZE
  -- renders the same planned estimate (estimator.md §8.3)
  let regexCall = if fname `elem` ["regexp_matches", "regexp_split_to_table"] then 1 else 0
      est = Est rows rows noUnits {uOther = rows, uOps = regexCall + sum (map opNodes args)}
      node = leafNode ("SRF " ++ fname) "-" est
      run m sink = do
        vals <- mapM (\a -> exRun a m) args
        gen m vals sink
  pure (Rel bs run Nothing [label] (Just node) IS.empty, lateral)

-- JSON_TABLE (json-table.md §3) ---------------------------------------------------------------------

-- | A resolved JSON_TABLE column: its flat output index and kind.
data JtCol
  = JtOrd Int
  | JtReg Int SqlType JsonPath Bool String ResolvedBehavior ResolvedBehavior -- ^ index, type, path, query?, wrapper, on empty, on error
  | JtExists Int SqlType JsonPath String -- ^ index, type, path, ON ERROR behavior
  | JtNested JsonPath [JtCol]

-- | JSON_TABLE as an implicitly lateral FROM source: the PASSING values, then the context, the root
-- path's row items, and the default plan's expansion (parent→child LEFT OUTER, sibling NESTED paths
-- UNIONed); one generated_row per output row.
planJsonTable :: Resolver -> JsonTable -> IO (Rel, Bool)
planJsonTable r jt = do
  before <- touched r
  ctx <- resolve r (jtContext jt) (Just tJsonb)
  unless (tKind (exType ctx) `elem` [KJsonb, KJson, KText, KUnknown]) $
    throwIO (sqlError "42804" ("the context item of JSON_TABLE must be json/jsonb/text, not " ++ typeName (exType ctx)))
  root <- compileJtPath (jtPath jt)
  binds <- resolvePassing r (jtPassing jt)
  outRef <- newIORef []
  cols <- resolveJtColumns r outRef (jtColumns jt)
  outCols <- reverse <$> readIORef outRef
  after <- touched r
  let lateral = after /= before
      names = map jpName (jtPassing jt)
      width = length outCols
      label = fromMaybe "json_table" (jtAlias jt)
      colNames = jtAliases jt ++ drop (length (jtAliases jt)) (map fst outCols)
  when (length (jtAliases jt) > width) $ throwIO (sqlError "42P10" "table has fewer columns than aliases specified")
  let bs = [binding [label] nm t | (nm, (_, t)) <- zip colNames outCols]
      node = leafNode ("SRF " ++ label) "-" (Est 1000 1000 noUnits {uOther = 1000, uOps = opNodes ctx})
      run m sink = do
        items <- passingItems m binds
        let vars name = case [(i, v) | (i, (n, v)) <- zip [1 ..] (zip names items), n == name] of
              ((i, v) : _) -> Just (JPE.Item v i 0)
              [] -> Nothing
            kv0 = length binds + 1
        cv <- exRun ctx m
        unless (isNull cv) $ do
          doc <- contextJson cv
          chargeCompile m root
          (res, rowItems) <- runPath m root doc (PathRun False False kv0 vars)
          case res of
            Left er | not (isSqlJsonError er) -> throwIO er
            Left _ -> pure ()
            Right _ -> do
              rows <- expandJt m vars kv0 cols rowItems
              let go [] = pure ()
                  go (a : rest) = do
                    guard m
                    chargeN m costGeneratedRow
                    let row = [fromMaybe (nullOf t) (lookup i a) | (i, (_, t)) <- zip [0 ..] outCols]
                    c <- sink row
                    when c (go rest)
              go rows
  pure (Rel bs run Nothing [label] (Just node) IS.empty, lateral)

compileJtPath :: String -> IO JsonPath
compileJtPath src = do
  v <- literalValue Nothing src tJsonpath
  case vDatum v of
    DJsonpath p -> pure p
    _ -> throwIO (sqlError "42804" "the path of JSON_TABLE must be a constant jsonpath")

resolveJtColumns :: Resolver -> IORef [(Name, SqlType)] -> [JsonTableColumn] -> IO [JtCol]
resolveJtColumns r outRef = mapM one
  where
    add nm t = do
      cur <- readIORef outRef
      writeIORef outRef ((nm, t) : cur)
      pure (length cur)
    defaultPath c = "$." ++ renderJson (JString (fromMaybe "" (jcName c)))
    one c = case jcKind c of
      "ordinality" -> JtOrd <$> add (fromMaybe "" (jcName c)) tI32
      "nested" -> do
        p <- compileJtPath (fromMaybe "$" (jcPath c))
        JtNested p <$> resolveJtColumns r outRef (jcChildren c)
      "exists" -> do
        t <- maybe (pure tBool) (resolveType r) (jcType c)
        p <- compileJtPath (fromMaybe (defaultPath c) (jcPath c))
        i <- add (fromMaybe "" (jcName c)) t
        pure (JtExists i t p (maybe "false" jbKind (jcOnError c)))
      _ -> do
        when (maybe False ((> 0) . tnDims) (jcType c)) $ throwIO (featureNotSupported "an array JSON_TABLE column is not supported yet")
        t <- maybe (pure tText) (resolveType r) (jcType c)
        when (jcOmitQuotes c) $ throwIO (featureNotSupported "JSON_TABLE OMIT QUOTES is not supported yet")
        let query = tKind t `elem` [KJson, KJsonb]
        when (not query && jcWrapper c /= "without") $ throwIO (featureNotSupported "a WRAPPER on a scalar JSON_TABLE column is not supported yet")
        p <- compileJtPath (fromMaybe (defaultPath c) (jcPath c))
        i <- add (fromMaybe "" (jcName c)) t
        oe <- resolveBehavior r (jcOnEmpty c) "null" t (jcType c)
        oer <- resolveBehavior r (jcOnError c) "null" t (jcType c)
        pure (JtReg i t p query (jcWrapper c) oe oer)

-- | Expand one COLUMNS level over its row items into sparse rows (index, value).
expandJt :: Meter -> (String -> Maybe JPE.Item) -> Int -> [JtCol] -> [Json] -> IO [[(Int, Value)]]
expandJt m vars kv0 cols items = fmap concat . forM (zip [1 :: Int ..] items) $ \(ord, item) -> do
  guard m
  local <- fmap concat . forM cols $ \c -> case c of
    JtOrd i -> pure [(i, vInt tI32 (fromIntegral ord))]
    JtReg i t p query wrapper oe oer -> do
      chargeCompile m p
      (res, seqItems) <- runPath m p item (PathRun False False kv0 vars)
      v <- case res of
        Left er
          | isSqlJsonError er -> applyBehavior m oer "ERROR" er t
          | otherwise -> throwIO er
        Right _ -> jsonColumnValue m (if query then "json_query" else "json_value") seqItems t wrapper oe oer
      pure [(i, v)]
    JtExists i t p onErr -> do
      chargeCompile m p
      (res, seqItems) <- runPath m p item (PathRun False True kv0 vars)
      b <- case res of
        Left er
          | not (isSqlJsonError er) -> throwIO er
          | onErr == "error" -> throwIO er
          | onErr == "true" -> pure (Just True)
          | onErr == "unknown" -> pure Nothing
          | otherwise -> pure (Just False)
        Right _ -> pure (Just (not (null seqItems)))
      v <- case b of
        Nothing -> pure (nullOf t)
        Just x
          | tKind t == KBool -> pure (vBool x)
          | isInteger t -> pure (vInt t (if x then 1 else 0))
          | otherwise -> throwIO (featureNotSupported "an EXISTS JSON_TABLE column must be boolean or integer this slice")
      pure [(i, v)]
    JtNested _ _ -> pure []
  let nested = [(p, cs) | JtNested p cs <- cols]
  nestedRows <-
    if null nested
      then pure [[]]
      else do
        union <- fmap concat . forM nested $ \(p, cs) -> do
          chargeCompile m p
          (res, childItems) <- runPath m p item (PathRun False False kv0 vars)
          case res of
            Left er | not (isSqlJsonError er) -> throwIO er
            Left _ -> expandJt m vars kv0 cs []
            Right _ -> expandJt m vars kv0 cs childItems
        pure (if null union then [[]] else union)
  pure [local ++ nr | nr <- nestedRows]

-- | The argument type of a json/jsonb set-returning function (json-sql-functions.md §3).
jsonSrfArg :: String -> Maybe SqlType
jsonSrfArg = \case
  n | n `elem` ["jsonb_array_elements", "jsonb_array_elements_text", "jsonb_object_keys", "jsonb_each", "jsonb_each_text"] -> Just tJsonb
  n | n `elem` ["json_array_elements", "json_array_elements_text", "json_object_keys", "json_each", "json_each_text"] -> Just tJson
  _ -> Nothing

jsonSrfColumns :: String -> Either SqlError ([(String, SqlType)], Bool)
jsonSrfColumns n
  | n == "jsonb_array_elements" = Right ([("value", tJsonb)], True)
  | n == "json_array_elements" = Right ([("value", tJson)], True)
  | n `elem` ["jsonb_array_elements_text", "json_array_elements_text"] = Right ([("value", tText)], True)
  | n `elem` ["jsonb_object_keys", "json_object_keys"] = Right ([(n, tText)], False)
  | n == "jsonb_each" = Right ([("key", tText), ("value", tJsonb)], True)
  | n == "json_each" = Right ([("key", tText), ("value", tJson)], True)
  | otherwise = Right ([("key", tText), ("value", tText)], True)

-- | One row per element / key / member; a NULL document yields no rows; one generated_row each.
jsonSrfRows :: String -> Meter -> Value -> ([Value] -> IO Bool) -> IO ()
jsonSrfRows n m v emit
  | isNull v = pure ()
  | otherwise = do
      rows <- case vDatum v of
        DJsonb j -> jsonbRows j
        DJson t -> do
          -- the de-escaping forms check the whole document, after a root container of the wrong
          -- kind (json.md §4.2); json_array_elements only lexes
          let arrays = "array_elements" `isInfix` n
          when (n /= "json_array_elements") $ do
            case jsonRoot t of
              Just '{' | arrays -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on a non-array"))
              Just '[' | not arrays -> throwIO (sqlError "22023" (if "object_keys" `isInfix` n then "cannot call " ++ n ++ " on an array" else "cannot deconstruct an array as an object"))
              _ -> pure ()
            either throwIO pure (decodeCheck t)
          case rawParse t of
            Just raw -> jsonRows raw
            Nothing -> throwIO (invalidText "invalid input syntax for type json")
        _ -> pure []
      let go [] = pure ()
          go (row : rest) = do
            guard m
            chargeN m costGeneratedRow
            c <- emit row
            when c (go rest)
      go rows
  where
    textual = "_text" `isSuffixOfS` n
    isSuffixOfS a b = reverse a == take (length a) (reverse b)
    jsonbText j = case j of
      JNull -> pure (nullOf tText)
      JString s -> pure (vText s)
      other -> do
        let t = renderJson other
        case other of
          JArray _ -> scalarInput m (fromIntegral (utf8Length t))
          JObject _ -> scalarInput m (fromIntegral (utf8Length t))
          _ -> pure ()
        pure (vText t)
    jsonbRows j
      | "array_elements" `isInfix` n = case j of
          JArray xs -> if textual then mapM (fmap pure . jsonbText) xs else pure [[vJsonb x] | x <- xs]
          JObject _ -> throwIO (sqlError "22023" "cannot extract elements from an object")
          _ -> throwIO (sqlError "22023" "cannot extract elements from a scalar")
      | "object_keys" `isInfix` n = case j of
          JObject ms -> pure [[vText k] | (k, _) <- ms]
          JArray _ -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on an array"))
          _ -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on a scalar"))
      | otherwise = case j of
          JObject ms -> forM ms $ \(k, x) -> if textual then (\t -> [vText k, t]) <$> jsonbText x else pure [vText k, vJsonb x]
          JArray _ -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on an array"))
          _ -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on a scalar"))
    rawTextVal raw = case raw of
      RScal JNull _ -> nullOf tText
      RScal (JString s) _ -> vText s
      other -> vText (rawText other)
    jsonRows raw
      | "array_elements" `isInfix` n = case raw of
          RArr xs _ -> pure [[if textual then rawTextVal x else vJson (rawText x)] | x <- xs]
          RObj _ _ -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on a non-array"))
          _ -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on a scalar"))
      | "object_keys" `isInfix` n = case raw of
          RObj ms _ -> pure [[vText k] | (k, _) <- ms]
          RArr _ _ -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on an array"))
          _ -> throwIO (sqlError "22023" ("cannot call " ++ n ++ " on a scalar"))
      | otherwise = case raw of
          RObj ms _ -> pure [[vText k, if textual then rawTextVal x else vJson (rawText x)] | (k, x) <- ms]
          RArr _ _ -> throwIO (sqlError "22023" "cannot deconstruct an array as an object")
          _ -> throwIO (sqlError "22023" "cannot deconstruct a scalar")
    isInfix a b = any (\k -> take (length a) (drop k b) == a) [0 .. length b - length a]

-- | generate_series over the promoted integer type, or the numeric overload when any argument is
-- decimal.
seriesGenerator :: [Expression] -> IO (String, SqlType, Meter -> [Value] -> (Value -> IO Bool) -> IO ())
seriesGenerator args = do
  unless (length args `elem` [2, 3]) $ throwIO (undefinedFunction "function generate_series does not exist")
  let ts = map exType args
      known = [t | t <- ts, tKind t /= KUnknown]
  when (any isFloat known || any (\t -> not (isInteger t) && tKind t /= KDecimal) known) $
    throwIO (undefinedFunction ("function generate_series(" ++ joinWith ", " (map typeName ts) ++ ") does not exist"))
  if any ((== KDecimal) . tKind) known
    then pure ("generate_series", tDecimal, numericSeries)
    else do
      let t = foldl promote tI64 [x | x <- known] `seq` foldl promote (if null known then tI64 else head known) known
          promote a b = if fixedWidth' b > fixedWidth' a then b else a
          fixedWidth' x = case tKind x of
            KI16 -> 2 :: Int
            KI32 -> 4
            _ -> 8
      pure ("generate_series", t, integerSeries t)
  where
    joinWith sep = foldr1 (\a b -> a ++ sep ++ b)
    integerSeries t m vals emit
      | any isNull vals = pure ()
      | otherwise = do
          let start = toInteger (intOf (head vals))
              stop = toInteger (intOf (vals !! 1))
              step = if length vals == 3 then toInteger (intOf (vals !! 2)) else 1
              (lo, hi) = (intMinOf t, intMaxOf t)
          when (step == 0) $ throwIO (sqlError "22023" "step size cannot be equal to zero")
          let go v
                | (step > 0 && v > stop) || (step < 0 && v < stop) = pure ()
                | otherwise = do
                    guard m
                    chargeN m costGeneratedRow
                    continue <- emit (vInt t (fromInteger v))
                    let next = v + step
                    when (continue && next >= lo && next <= hi) (go next)
          go start
    numericSeries m vals emit
      | any isNull vals = pure ()
      | otherwise = do
          let dec v = if isInteger (vType v) then decFromInteger (toInteger (intOf v)) else decOf v
              start = dec (head vals)
              stop = dec (vals !! 1)
              step = if length vals == 3 then dec (vals !! 2) else decFromInteger 1
          when (decIsZero step) $ throwIO (sqlError "22023" "step size cannot equal zero")
          let positive = not (decIsNegative step)
              go v = do
                decimalWork m "compare" v stop
                guard m
                let past = if positive then v > stop else v < stop
                unless past $ do
                  chargeN m costGeneratedRow
                  continue <- emit (vDec v)
                  decimalWork m "+" v step
                  when continue $ case decChecked (decAddUncapped v step) of
                    Right next -> go next
                    Left _ -> pure ()
          go start

intMinOf, intMaxOf :: SqlType -> Integer
intMinOf t = case tKind t of
  KI16 -> -32768
  KI32 -> -2147483648
  _ -> toInteger (minBound :: Int64)
intMaxOf t = case tKind t of
  KI16 -> 32767
  KI32 -> 2147483647
  _ -> toInteger (maxBound :: Int64)

-- | estimator.md §7.2: an exact checked count for literal bounds, else default_srf_rows.
estimateSeries :: [Expression] -> Int64
estimateSeries args = case mapM literalValueOf args of
  Just vals
    | any isNull vals -> 0
    | all (isInteger . vType) vals ->
        let [a, b] = take 2 (map (toInteger . intOf) vals)
            st = if length vals == 3 then toInteger (intOf (vals !! 2)) else 1
         in count a b st
    | all (\v -> isInteger (vType v) || tKind (vType v) == KDecimal) vals ->
        let decs = [if isInteger (vType v) then decFromInteger (toInteger (intOf v)) else decOf v | v <- vals]
            sc = maximum (map dScale decs)
            unscaled d = dCoef d * 10 ^ (sc - dScale d)
            us = map unscaled decs
            st = if length us == 3 then us !! 2 else 10 ^ sc
         in if all (\u -> u >= toInteger (minBound :: Int64) && u <= toInteger (maxBound :: Int64)) us then count (head us) (us !! 1) st else 1000
  _ -> 1000
  where
    count a b st
      | st == 0 = 0
      | st > 0 && a > b = 0
      | st < 0 && a < b = 0
      | otherwise = let n = (b - a) `div` st + 1 in fromInteger (min n (toInteger (maxBound :: Int64)))

isJoinFrom :: From -> Bool
isJoinFrom = \case
  FJoin {} -> True
  _ -> False

-- | One non-SRF FROM input: a parenthesized join is one derived input whose body is `SELECT *`
-- over it (grammar.md §15).
planLeafWith :: QCtx -> From -> IO Rel
planLeafWith ctx f = case f of
  FGrouped inner Nothing [] | isJoinFrom inner -> do
    shapeRel <- planFrom ctx f
    -- every binding in slot order, hidden USING copies included, so rows match the bindings
    let refOf b = if null (bQualifier b) then ColName [bName b] else ColName [last (bQualifier b), bName b]
        qualifiedOk = all (\b -> not (null (bQualifier b))) (relBindings shapeRel)
        bodyItems = if qualifiedOk then [Item (refOf b) Nothing | b <- relBindings shapeRel] else [Item (Star []) Nothing]
    p <- planStatement ctx (SSelect (Select bodyItems Nothing [] Nothing Nothing False [inner] [] Nothing [] [] False))
    pure shapeRel {relRun = plRun p, relNode = plExplain p, relTable = Nothing}
  _ -> planFrom ctx f

-- | Plan each FROM input, resolve each join's ON (or USING/NATURAL equalities) over the inputs to
-- its left and itself, and build the combined bindings.
planMultiFrom :: QCtx -> Frame -> [From] -> [(String, Maybe Expr, [Name], Bool)] -> IO (Rel, [LeafIn], [[(Index, Maybe Expression)]], [EdgeIn])
planMultiFrom ctx frame froms edgeSyn = do
  let planLeaf = planLeafWith ctx
  srfLateral <- newIORef IS.empty
  lateralTouched <- newIORef IS.empty
  relsRef <- newIORef []
  let
      -- the right side of a RIGHT / FULL join sees only the comma items before that join chain; a
      -- reference to the join's own left side is 42P10 (PostgreSQL's invalid FROM-clause reference)
      lateralItem fi planIt = do
        prior <- reverse <$> readIORef relsRef
        let (kind, start) = if fi == 0 then ("", 0) else let (k, _, _, _) = edgeSyn !! (fi - 1) in case break (== '@') k of
              (kk, '@' : st) -> (kk, read st :: Int)
              (kk, _) -> (kk, 0)
            visible = if kind `elem` ["right", "full"] then take start prior else prior
            mk bs = (\x -> x {rFromLeft = True}) <$> newResolver (qcArgs ctx) (concatMap relBindings bs) frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
        -- under RIGHT / FULL the refused relations stay in the namespace, forbidden (42P10)
        sr <- if length visible < length prior
          then do
            x <- mk prior
            let nVisible = length (concatMap relBindings visible)
            pure x {rForbidden = IS.fromList [nVisible .. length (rBindings x) - 1]}
          else mk visible
        (rl, lat) <-
          planIt sr `catch` \(e :: SqlError) ->
            if errCode e `elem` ["42P01", "42703"] && length visible < length prior
              then do
                sr' <- mk prior
                ok <- (Just <$> planIt sr') `catch` \(_ :: SqlError) -> pure Nothing
                case ok of
                  Just _ -> throwIO (sqlError "42P10" "invalid reference to FROM-clause entry")
                  Nothing -> throwIO e
              else throwIO e
        when lat $ modifyIORef' srfLateral (IS.insert fi)
        -- a lateral source's reads of earlier items are touched columns of those items
        touched sr >>= \tc -> modifyIORef' lateralTouched (IS.union tc)
        modifyIORef' relsRef (rl :)
        pure rl
  rels <- forM (zip [0 :: Int ..] froms) $ \(fi, f) -> case f of
    FFunction fc alias cols defs _ -> lateralItem fi (\sr -> planSrf sr fc alias cols defs)
    FJsonTable jt -> lateralItem fi (`planJsonTable` jt)
    -- a LATERAL derived table (or a parenthesized join holding one) sees the FROM items before it
    -- as an outer scope; it re-runs per left row when it reads them
    _ | fi > 0 && (hasLateral f || implicitLateral f) -> lateralItem fi $ \sr -> do
          corr <- newIORef False
          let sr' = sr {rOnCorrelated = writeIORef corr True >> rOnCorrelated sr}
          rl <- planLeafWith (nestedCtx ctx sr') f
          c <- readIORef corr
          pure (rl, c)
    _ -> do
      rl <- planLeaf f
      modifyIORef' relsRef (rl :)
      pure rl
  let planLeaf' = ()
  let _ = planLeaf'
  lateralSet <- readIORef srfLateral

  let labelsSeen = scanl (++) [] (map relLabels rels)
  forM_ (zip (tail rels) (tail labelsSeen)) $ \(rl, seen) ->
    forM_ (relLabels rl) $ \lab -> when (lab `elem` seen) $ throwIO (sqlError "42712" ("table name \"" ++ lab ++ "\" specified more than once"))
  let scopeOf j = let (k, _, _, _) = edgeSyn !! j in case break (== '@') k of
        (_, '@' : start) -> read start
        _ -> 0 :: Int
      edgeSyn' = [(takeWhile (/= '@') k, o, u, nat) | (k, o, u, nat) <- edgeSyn]
      kinds = map (\(k, _, _, _) -> k) edgeSyn'
      nullableAt i = or [ (k == "left" && i == j + 1) || (k == "right" && i <= j) || (k == "full" && i <= j + 1) | (j, k) <- zip [0 ..] kinds ]
      usingOf j = let (_, _, u, nat) = edgeSyn !! j in (u, nat)
      -- USING/NATURAL: the right input's copies hide from bare lookup
      hidden i bs
        | i == 0 = bs
        | otherwise =
            let (u, nat) = usingOf (i - 1)
                leftNames = concatMap (map bName . relBindings) (take i rels)
                cols = if nat then [bName b | b <- bs, bName b `elem` leftNames] else u
             in if kinds !! (i - 1) == "right" then bs else [if bName b `elem` cols then b {bQualifiedOnly = True} else b | b <- bs]
      rightHidden i bs =
        let later = [(j, u, nat) | j <- [i .. length kinds - 1], kinds !! j == "right", let (u, nat) = usingOf j]
            cols = concat [if nat then [bName b | b <- relBindings (rels !! (j + 1)), bName b `elem` map bName bs] else u | (j, u, nat) <- later]
         in [if bName b `elem` cols then b {bQualifiedOnly = True} else b | b <- bs]
      leafBindings = [rightHidden i (hidden i [if nullableAt i then b {bWholeNullable = True} else b | b <- relBindings rl]) | (i, rl) <- zip [0 ..] rels]
      allBindings = concat leafBindings
  onTouched <- newIORef IS.empty
  edges <- forM (zip [0 :: Int ..] edgeSyn') $ \(j, (kind, on, using, natural)) -> do
    let scope = scopeOf j
        pad = [b {bQualifiedOnly = True, bQualifier = ["$hidden" ++ show i]} | (i, b) <- zip [0 :: Int ..] (concat (take scope leafBindings))]
        prefixBindings = pad ++ concat (take (j + 2 - scope) (drop scope leafBindings))
        leftBs = concat (take (j + 1 - scope) (drop scope leafBindings))
        rightBs = relBindings (rels !! (j + 1))
        cols = if natural then [bName b | b <- rightBs, not (bQualifiedOnly b), bName b `elem` map bName leftBs] else using
        -- each side's own column by position (an unlabeled side has no qualifier to name it by)
        slotOf base bs c = case [i | (i, b) <- zip [0 :: Int ..] bs, bName b == c, not (bQualifiedOnly b)] ++ [i | (i, b) <- zip [0 :: Int ..] bs, bName b == c] of
          (i : _) -> ColName ["$slot", show (base + i)]
          [] -> ColName [c]
        conds = [Binary "=" (slotOf (length pad) leftBs c) (slotOf (length pad + length leftBs) rightBs c) | c <- cols]
    forM_ cols $ \c -> when (c `notElem` map bName leftBs || c `notElem` map bName rightBs) $ throwIO (undefinedColumn ("column \"" ++ c ++ "\" specified in USING clause does not exist"))
    forM_ cols $ \c -> when (any (\b -> bName b == c && isJust (bGen b)) (leftBs ++ rightBs)) $
      throwIO (featureNotSupported ("a USING or NATURAL join on virtual generated column \"" ++ c ++ "\" is not supported yet"))
    r0 <- newResolver (qcArgs ctx) prefixBindings frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
    let movedOf e = case e of
          Binary "and" a b -> movedOf a ++ movedOf b
          Stored mk x | mk == movedOnMarker -> [x]
          _ -> []
        moved = maybe [] movedOf on
        movedWhole = not (null moved) && length moved == maybe 0 (length . conjuncts) on
    -- the conjuncts moved into a body keep the hash-join gate's view of the authored ON
    rMoved <- newResolver (qcArgs ctx) prefixBindings frame (qcOuter ctx) (queryHooks ctx) Nothing
    movedSafe <- fmap and . forM moved $ \x -> (hashSafeConjunct <$> resolveFoldedPredicate rMoved x) `catch` \(_ :: SqlError) -> pure False
    cond <- case (fmap stripMovedOn on, conds) of
      (Just e, _) -> Just <$> resolveFoldedPredicate r0 e
      (Nothing, cs@(_ : _)) -> Just <$> resolveFoldedPredicate r0 (foldl1 (Binary "and") cs)
      _ -> pure Nothing
    forM_ cond $ \c -> when (exType c /= tBool) $ throwIO (typeMismatch "argument of JOIN/ON must be type boolean")
    mapM_ (markKeyBound ctx) cond
    tc <- touched r0
    modifyIORef' onTouched (IS.union tc)
    pure (EdgeIn (if kind == "inner" && isNothing cond then "cross" else kind) cond movedWhole (not movedSafe))
  let offs = scanl (+) 0 (map length leafBindings)
  preds <- forM (zip rels offs) $ \(rl, off) -> case relTable rl of
    Just (t, _) -> resolveIndexPredicatesAt off (queryHooks ctx) t
    Nothing -> pure []
  let leafIn (rl, f) =
        let (kind, label) = case (relTable rl, f) of
              (Just (t, _), _) -> (LBase, "Scan " ++ displayName (tblName t))
              (_, FTable qn _ _) | M.member (last qn) (qcCtes ctx) -> (LCte, "CTE Scan " ++ last qn)
              (_, FTable qn _ _) | isJust (catalogRelation (last qn)), not (M.member (last qn) (snViews (qcSnapshot ctx))) -> (LCatalog, "Catalog Scan " ++ last qn)
              (_, FTable qn alias _) -> (LDerived, "Subquery " ++ fromMaybe (last qn) alias)
              (_, FDerived _ (Just a) _ _) | Just cn <- lookup a (qcInlined ctx) -> (LDerived, "CTE Scan " ++ cn)
              (_, FDerived _ alias _ _) -> (LDerived, maybe "Subquery" ("Subquery " ++) alias)
              (_, FFunction fc alias _ _ _) -> (LSrf, "SRF " ++ fromMaybe (fName fc) alias)
              _ -> (LOther, "Subquery")
         in LeafIn (relBindings rl) (relRun rl) (fmap fst (relTable rl)) label (relNode rl) False kind
      ins = [li {liBindings = bs, liLateral = IS.member i lateralSet} | (i, li, bs) <- zip3 [0 ..] (map leafIn (zip rels froms)) leafBindings]
      combined = Rel allBindings (\_ _ -> pure ()) Nothing (concatMap relLabels rels) Nothing IS.empty
  ot <- readIORef onTouched
  lt <- readIORef lateralTouched
  pure (combined {relTouched = IS.union ot lt}, ins, preds, edges)

-- | Resolve ORDER BY keys: an ordinal or output label binds the projection, else an input
-- expression (grammar.md §10).
orderKeyExprs :: Resolver -> [Item] -> [String] -> [Order] -> IO [Expr]
orderKeyExprs _ items names ords = forM ords $ \o -> case oExpr o of
  Lit LInteger t -> do
    n <- either throwIO pure (parseIntegerLiteral t)
    when (n < 1 || n > toInteger (length items)) $ throwIO (sqlError "42P10" ("ORDER BY position " ++ show n ++ " is not in select list"))
    pure (itemExpr (items !! (fromInteger n - 1)))
  ColName [nm] | nm `elem` names -> do
    let idxs = [i | (i, n) <- zip [0 ..] names, n == nm]
        exprs = nub' [itemExpr (items !! i) | i <- idxs]
    when (length exprs > 1) $ throwIO (sqlError "42702" ("ORDER BY \"" ++ nm ++ "\" is ambiguous"))
    pure (head exprs)
  e -> pure e
  where
    nub' = foldr (\x acc -> if x `elem` acc then acc else x : acc) []

-- | Whether ORDER BY is served by the base table's primary-key order (cost.md §3).
pkOrderElided :: Rel -> [Order] -> [Expr] -> Maybe Bool
pkOrderElided rel ords keys = case relTable rel of
  Just (t, alias) | not (null (tblPrimaryKey t)) && not (null ords) ->
    let pk = tblPrimaryKey t
        label = fromMaybe (tblName t) alias
        colOf e = case e of
          ColName [n] -> lookup n (zip (map bName (relBindings rel)) [0 ..])
          ColName [q, n] | q == label -> lookup n (zip (map bName (relBindings rel)) [0 ..])
          _ -> Nothing
        okAt i (o, k) = i < length pk && colOf k == Just (pk !! i) && isNothing (oNullsFirst o) && all (/= KUnknown) [] && collOk (pk !! i)
        collOk c = colCollation (tblColumns t !! c) == "C" || not (collatable (colType (tblColumns t !! c)))
        allAsc = all (not . oDesc) ords
        allDesc = all oDesc ords
        prefixOk = and (zipWith3 (\i o k -> okAt i (o, k)) [0 ..] ords keys) && length ords <= length pk
     in if prefixOk && allAsc then Just False else if prefixOk && allDesc && length ords >= length pk then Just True else Nothing
  _ -> Nothing

-- | The single-base-relation physical inputs: (shape, table, resolved partial-index predicates).
singlePhys :: QCtx -> Rel -> Resolver -> Maybe Expression -> Maybe Expression -> Maybe Expression -> (Int -> Shape) -> IO (Maybe (Shape, Table, [(Index, Maybe Expression)]))
singlePhys ctx rel r _ _ _ mkShape = case relTable rel of
  Just (t, _) -> do
    tch <- touched r
    preds <- resolveIndexPredicates (queryHooks ctx) t
    pure (Just (mkShape (IS.size tch), t, preds))
  Nothing -> pure Nothing

bareColumn :: Expression -> Bool
bareColumn e = case exNode e of
  NColumn _ -> isNothing (exFolded e)
  _ -> False

literalInt :: Maybe Expression -> Maybe Int64
literalInt me = me >>= literalValueOf >>= \v -> if isNull v then Nothing else Just (intOf v)

-- | Every PARTITION BY / ORDER BY expression of the WINDOW clause.
-- | The WINDOW clause entries no window function uses: their aggregates are never computed, so
-- they are checked with each aggregate call standing in as NULL.
windowClauseExprsChecked :: Select -> [Expr]
windowClauseExprsChecked sel =
  concat [map (if n `elem` used then id else nullAggs) (wsPartition w ++ map oExpr (wsOrder w)) | (n, w) <- selWindows sel]
  where
    used = usedWindowNames sel
    nullAggs e
      | isAggregateCall e = Lit LWord "null"
      | otherwise = case e of
          Subquery _ -> e
          Exists _ -> e
          Binary op a b -> Binary op (nullAggs a) (nullAggs b)
          Unary op a -> Unary op (nullAggs a)
          Paren a -> Paren (nullAggs a)
          Cast a t -> Cast (nullAggs a) t
          Call f -> Call f {fArgs = map nullAggs (fArgs f)}
          _ -> e

-- | The named windows a window function uses, directly or as another window's base.
usedWindowNames :: Select -> [Name]
usedWindowNames sel = close [n | WindowCall _ spec nm <- concatMap collectWindowCalls (map itemExpr (selItems sel) ++ map oExpr (selOrder sel)), n <- maybe [] pure nm ++ maybe [] (maybe [] pure . wsBase) spec]
  where
    close ns = let more = [b | (n, w) <- selWindows sel, n `elem` ns, Just b <- [wsBase w], b `notElem` ns] in if null more then ns else close (ns ++ more)

windowClauseExprs :: Select -> [Expr]
windowClauseExprs sel = concat [wsPartition s ++ map oExpr (wsOrder s) | (_, s) <- selWindows sel]

-- | Resolve every WINDOW-clause expression in the query's (grouped) context, referenced or not.
checkWindowClauseExprs :: Select -> (Expr -> IO ()) -> IO ()
checkWindowClauseExprs sel check = forM_ (windowClauseExprsChecked sel) $ \e -> do
  unless (null (collectWindowCalls e)) $ throwIO (sqlError "42P20" "window functions are not allowed in window definitions")
  check e

planPlain :: QCtx -> Select -> Rel -> Frame -> Resolver -> [Item] -> [String] -> Maybe Expression -> Maybe Prepared -> Maybe Expression -> Maybe Expression -> IO Plan
planPlain ctx sel rel frame r items names wh jp lim off = do
  probes <- newPipelineProbes
  topNCap <- newIORef (maxBound :: Int64)
  curRelRow <- newIORef (0 :: Int64)
  relHeldRef <- newIORef (0 :: Int64)
  checkWindowClauseExprs sel (\e -> () <$ resolve r e Nothing)
  let winCalls = concatMap (collectWindowCalls . itemExpr) items ++ concatMap (collectWindowCalls . oExpr) (selOrder sel)
  (pr, pf, winStage) <-
    if null winCalls
      then pure (r, frame, Nothing)
      else do
        specs <- mapM (resolveWindow sel r) winCalls
        wframe <- newFrame
        let wb = [(binding ["$win"] ("w" ++ show i) (wsType sp)) {bQualifiedOnly = True, bColl = winColl sp} | (i, sp) <- zip [0 :: Int ..] specs]
            tbl = [(c, ColName ["$win", "w" ++ show i]) | (i, c) <- zip [0 :: Int ..] winCalls]
        wr <- newResolver (qcArgs ctx) (relBindings rel ++ wb) wframe (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
        pure (wr, wframe, Just (specs, tbl))
  let subW e = maybe e (\(_, tbl) -> substitute tbl e) winStage
  forM_ items $ \it -> case itemExpr it of
    Param i -> markFreeParam (qcMeter ctx) i
    _ -> pure ()
  projections <- forM items $ \it -> inParamClause pr 2 (resolveFolded pr (subW (itemExpr it)) Nothing)
  let distinct = selDistinct sel && null (selDistinctOn sel)
  when distinct $ forM_ projections $ \p -> either throwIO pure (requireComparable (exType p)) >> sortTarget p
  orderSyntax0 <- orderKeyExprs pr items names (selOrder sel)
  orderKeys0 <- forM orderSyntax0 $ \k -> do
    -- an uncorrelated subquery in an expression key runs at most once, on first use, like one in any
    -- other clause (cost.md "Subqueries", 637bd3e7a; FINDINGS.md 32)
    e <- resolveFolded pr (subW k) Nothing
    either throwIO pure (requireComparable (exType e))
    sortTarget e
    pure e
  when distinct $ forM_ orderSyntax0 $ \k -> unless (k `elem` map itemExpr items) $ throwIO (sqlError "42P10" "for SELECT DISTINCT, ORDER BY expressions must appear in select list")
  donInfo <- distinctOnPlan pr subW items names sel orderSyntax0 orderKeys0
  let distinctOn = isJust donInfo
      (orderSyntax, orderKeys, dirs, dedupN) = case donInfo of
        Just (sx, ks, ds, n) -> (sx, ks, ds, n)
        Nothing -> (orderSyntax0, orderKeys0, selOrder sel, 0)
  when (isJust winStage) $ do
    tp <- touched pr
    mapM_ (markTouched r) [i | i <- IS.toList tp, i < length (relBindings rel)]
  let winShape = fmap (\(specs, _) -> (concat [wsPart sp ++ map (\(e, _, _) -> e) (wsOrd sp) ++ wsArgs sp | sp <- specs], length specs)) winStage
  physInfo <- singlePhys ctx rel r wh lim off $ \tch -> Shape
    { shWhere = wh
    , shAgg = Nothing
    , shDistinct = distinct
    , shOrderCount = length dirs
    , shOrderExprs = [k | k <- orderKeys, not (bareColumn k)]
    , shLimit = literalInt lim
    , shOffset = literalInt off
    , shProj = projections
    , shTouched = tch
    , shWindow = winShape
    , shDistinctOn = if distinctOn then Just (take dedupN orderKeys) else Nothing
    }
  tchAll <- touched r
  -- a DISTINCT ON plan keeps its effective sort (the ORDER BY with the unmatched ON keys appended)
  -- for the order rules (planner.md §4)
  let orderCols = forM (zip orderKeys dirs) $ \(k, o) -> case exNode k of
        NColumn i | Nothing <- exFolded k, storedOrder i k -> Just (i, oDesc o, maybe (oDesc o) id (oNullsFirst o))
        _ -> Nothing
      -- a key under another collation than its column's does not follow the stored key order
      storedOrder i k =
        let colColl = case drop i (relBindings rel) of
              (b : _) -> fromMaybe "C" (Jed.Expr.cName (bColl b))
              [] -> "C"
         in fromMaybe "C" (Jed.Expr.cName (exColl k)) == colColl || not (collatableType (exType k))
      collatableType ty = collatable ty
      phys = fmap (\(mk, t, preds) -> let sh = mk in choosePhys t preds sh orderCols) physInfo
      joinShape = Shape
        { shWhere = jp >>= pResidual
        , shAgg = Nothing
        , shDistinct = distinct
        , shOrderCount = length dirs
        , shOrderExprs = [k | k <- orderKeys, not (bareColumn k)]
        , shLimit = literalInt lim
        , shOffset = literalInt off
        , shProj = projections
        , shTouched = 0
        , shWindow = winShape
        , shDistinctOn = if distinctOn then Just (take dedupN orderKeys) else Nothing
        }
      joinChoice = fmap (\p -> pChoose p joinShape orderCols tchAll) jp
      explainNode = case joinChoice of
        Just jc -> Just (pipelineAbove (chNode jc) joinShape (chPkOrdered jc) (if chPkOrdered jc then Nothing else topKFor OrdNone joinShape) (whereContradiction wh))
        Nothing -> case phys of
          Just ph -> Just (estimatePipeline ph (maybe undefined (\(sh, _, _) -> sh) physInfo))
          Nothing -> fmap (\n -> pipelineAbove n joinShape {shWhere = wh} False (topKFor OrdNone joinShape {shWhere = wh}) (whereContradiction wh)) (fmap (wrapSingle ctx (selFrom sel)) (relNode rel))
      elided = case (joinChoice, phys) of
        (Just jc, _) -> if chPkOrdered jc then Just False else Nothing
        (_, Just ph) -> case phOrder ph of
          OrdPk rv -> Just rv
          OrdIndex _ _ -> Just False
          OrdNone -> Nothing
        _ -> if distinctOn then Nothing else pkOrderElided rel (selOrder sel) orderSyntax
      reverseScan = elided == Just True
      blockingSort = (distinctOn && isNothing elided) || (not (null (selOrder sel)) && isNothing elided)
      streamDistinctOn = distinctOn && isJust elided
      types = map exType projections
      colls = map exColl projections
      contradiction = whereContradiction wh
      filterE = maybe wh pResidual jp
      passes m = if isJust winStage then pure True else passes0 m
      passes0 m = case filterE of
        Nothing -> pure True
        Just e -> atStage m (Just (prFilter probes)) $ do
          v <- exRun e m
          let ok = not (isNull v) && boolOf v
          -- a WHERE reject is released when it is discarded (memory.md §5.3)
          unless ok $ do
            b <- readIORef curRelRow
            when (b > 0) $ releaseBytes m "where reject" b >> modifyIORef' relHeldRef (subtract b)
          pure ok
      produce m out = do
        chargeN m costRowProduced
        vals <- mapM (\p -> exRun p m) projections
        out vals
      streamDistinct = distinct && not blockingSort && isJust elided
      lazy = not blockingSort && (not distinct || streamDistinct) && isNothing winStage
      source m sink = case winStage of
        Nothing -> source0 m sink
        Just (specs, _) -> do
          rowsRef <- newIORef []
          countRef <- newIORef (0 :: Int64)
          cap <- readIORef topNCap
          source0 m $ \vals -> do
            setFrame frame vals
            ok <- passes0 m
            when ok (modifyIORef' rowsRef (vals :) >> modifyIORef' countRef (+ 1))
            n <- readIORef countRef
            pure (n < cap)
          rows <- reverse <$> readIORef rowsRef
          ext <- atStage m (Just (prWindow probes)) (computeWindows m frame specs rows)
          let go [] = pure ()
              go (x : xs) = do
                c <- sink x
                when c (go xs)
          go ext
      source0 m sink = staged (Just (prFrom probes)) sourceM m sink
      -- query memory (memory.md §5.4): the lane Go would take decides what the scan holds
      relMask = [IS.member i tchAll | i <- [0 .. length (relBindings rel) - 1]]
      singleBase = isNothing joinChoice && isJust (relTable rel)
      boundFullOrPk = case phys of
        Just ph -> case cBound (phCand ph) of
          BFull -> not (cSibling (phCand ph))
          BPk {} -> True
          _ -> False
        Nothing -> True
      allBare = not (null projections) && all bareColumn projections
      noOrderLimit = null (selOrder sel) && isNothing lim && isNothing off
      laneColumnar = singleBase && not distinct && null (selDistinctOn sel) && isNothing winStage && noOrderLimit && boundFullOrPk && allBare
      laneStreaming = singleBase && isNothing winStage && not distinct && null (selDistinctOn sel) && (if null (selOrder sel) then isJust lim || not allBare else isJust elided)
      -- the streaming external sort (Go execStreamingSort): one base table, an ORDER BY of columns
      -- the scan does not satisfy, nothing blocking besides the sort
      laneSort = singleBase && boundFullOrPk && not (null (selOrder sel)) && isNothing elided && all bareColumn orderKeys && not distinct && null (selDistinctOn sel) && isNothing winStage
      laneEager = isNothing joinChoice && not laneColumnar && not laneStreaming && not laneSort
      sourceM m sink
        | memActive m && laneEager = do
            -- the eager lane materializes its relation first (memory.md §5.1): a base table's row
            -- under its touched mask; a produced relation arrives as its projected rows and is
            -- re-measured under the mask
            rowsRef <- newIORef []
            source1 m (\vals -> do
              admitBytes m "relation row" (if isJust (relTable rel) then rowBytesMasked relMask vals else rowBytes vals)
              modifyIORef' rowsRef (vals :)
              pure True)
            rows <- reverse <$> readIORef rowsRef
            unless (isJust (relTable rel)) $ releaseBytes m "relation re-measure" (sum [rowBytes v - rowBytesMasked relMask v | v <- rows])
            let go [] = pure ()
                go (x : xs) = do
                  writeIORef curRelRow (rowBytesMasked relMask x)
                  c <- sink x
                  when c (go xs)
            go rows
            writeIORef curRelRow 0
            modifyIORef' relHeldRef (+ sum (map (rowBytesMasked relMask) rows))
        | otherwise = source1 m sink
      source1 m sink = case (joinChoice, phys, relTable rel) of
        (Just jc, _, _) -> chRun jc m sink
        (_, Just ph, Just (t, _)) -> physSource ph lazy (tableRowValues t) m sink
        _ -> if reverseScan then reverseRun rel m sink else relRun rel m sink
      -- the windowed top-N (window.md §5.2a): a backward window over the PK scan order with a
      -- LIMIT reads only the first OFFSET+LIMIT survivors
      windowTopN = case (joinChoice, phys, winStage, elided) of
        (Nothing, Just ph, Just (specs, _), Just rev)
          | not distinct && null (selDistinctOn sel) && isJust lim && all bareColumn orderKeys
          , pullScan ph
          , all (prefixSafe (phTable ph) rev) specs -> True
        _ -> False
      pullScan ph = case cBound (phCand ph) of
        BFull -> not (cSibling (phCand ph))
        BPk {} -> True
        _ -> False
      prefixSafe t rev sp =
        let keys = [(i, d, nf) | (k, d, nf) <- wsOrd sp, NColumn i <- [exNode k], isNothing (exFolded k)]
            bare = length keys == length (wsOrd sp) && all bareColumn (wsPart sp)
            fullPk = length keys >= length (tblPrimaryKey t)
            backward = case wsName sp of
              n | n `elem` ["row_number", "rank", "dense_rank", "lag"] -> True
              n | n `elem` ["percent_rank", "cume_dist", "ntile", "lead"] -> False
              _ -> case wnFrame sp of
                Nothing -> fullPk
                Just (mode, _, (ek, _, _), _) -> ek `elem` ["preceding", "unbounded_preceding"] || (ek == "current" && (mode == "rows" || fullPk))
         in null (wsPart sp) && bare && not (null keys) && pkOrder t keys == Just rev && backward
      run m out = do
        -- a body block's key-bound sources run at its first setup, attributed to its WHERE (cost.md §3)
        -- (the sources' own plan nodes are not rendered: their whole cost is the WHERE's)
        atStage m (Just (prFilter probes)) (withFrozen m (runInits ctx m))
        limitN <- evalBound m lim maxBound "2201W"
        skipN <- evalBound m off 0 "2201X"
        writeIORef topNCap (if windowTopN then (if skipN > maxBound - limitN then maxBound else skipN + limitN) else maxBound)
        if contradiction
          then pure ()
          else if limitN == 0 && lazy
            then case joinChoice of
              Just jc -> chRunZero jc m
              Nothing -> forM_ phys (\ph -> physStart ph m)
          else if streamDistinctOn
            then do
              -- DISTINCT ON over the scan order: a row whose ON key equals the previous kept row's is
              -- dropped unprojected (unmetered compare); the scan stops when the window fills
              -- (cost.md §3 "SELECT DISTINCT ON")
              prevRef <- newIORef Nothing
              skipRef <- newIORef skipN
              remRef <- newIORef limitN
              let same a b = (isNull a && isNull b) || (not (isNull a) && not (isNull b) && compareValues a b == EQ)
              source m $ \vals -> do
                setFrame pf vals
                ok <- passes m
                if not ok
                  then pure True
                  else do
                    ks <- atStage m (Just (prSort probes)) (mapM (\k' -> exRun k' m) (take dedupN orderKeys))
                    prev <- readIORef prevRef
                    case prev of
                      Just p | and (zipWith same p ks) -> pure True
                      _ -> do
                        writeIORef prevRef (Just ks)
                        s <- readIORef skipRef
                        if s > 0
                          then writeIORef skipRef (s - 1) >> pure True
                          else do
                            continue <- produce m out
                            modifyIORef' remRef (subtract 1)
                            rm <- readIORef remRef
                            pure (continue && rm > 0)
          else if streamDistinct
            then do
              -- DISTINCT served by PK scan order dedups streaming and stops when the window fills
              seen <- newIORef []
              skipRef <- newIORef skipN
              remRef <- newIORef limitN
              source m $ \vals -> do
                setFrame pf vals
                ok <- passes m
                if not ok
                  then pure True
                  else do
                    pv <- atStage m (Just (prDistinct probes)) $ do
                      pv <- mapM (\p -> exRun p m) projections
                      mapM_ (\v -> chargeN m (payload v * costHashKey)) pv
                      pure pv
                    sn <- readIORef seen
                    if any (rowEq pv) sn
                      then pure True
                      else do
                        writeIORef seen (pv : sn)
                        s <- readIORef skipRef
                        if s > 0
                          then writeIORef skipRef (s - 1) >> pure True
                          else do
                            chargeN m costRowProduced
                            continue <- out pv
                            modifyIORef' remRef (subtract 1)
                            rm <- readIORef remRef
                            pure (continue && rm > 0)
          else
            if not blockingSort && not distinct
              then do
                -- streaming: scan → filter → window → project; stop when the window fills
                skipRef <- newIORef skipN
                remRef <- newIORef limitN
                source m $ \vals -> do
                  setFrame pf vals
                  ok <- passes m
                  if not ok
                    then pure True
                    else do
                      s <- readIORef skipRef
                      if s > 0
                        then writeIORef skipRef (s - 1) >> pure True
                        else do
                          continue <- produce m out
                          modifyIORef' remRef (subtract 1)
                          rm <- readIORef remRef
                          pure (continue && rm > 0)
              else
                if distinct && not blockingSort
                  then do
                    -- eager DISTINCT: project every filtered row, dedup, then window
                    seen <- newIORef []
                    kept <- newIORef []
                    seenHeld <- newIORef 0
                    source m $ \vals -> do
                      setFrame pf vals
                      ok <- passes m
                      when ok $ atStage m (Just (prDistinct probes)) $ do
                        pv <- mapM (\p -> exRun p m) projections
                        mapM_ (\v -> chargeN m (payload v * costHashKey)) pv
                        sn <- readIORef seen
                        unless (any (rowEq pv) sn) $ do
                          distinctKeep m seenHeld pv
                          writeIORef seen (pv : sn)
                          modifyIORef' kept (pv :)
                      pure True
                    rows <- reverse <$> readIORef kept
                    distinctDone m seenHeld
                    emitIdentity m out rows
                  else do
                    -- blocking sort: evaluate keys pre-sort, sort stably, window, project
                    acc <- newIORef []
                    -- query memory: the streaming sort's survivors are sort state (a top-k heap keeps
                    -- only what it retains, memory.md §6.4); the eager sort appends each ORDER BY
                    -- expression value to its buffered row (§5.1)
                    collatedSort <- any isJust <$> mapM (keyCollation m) orderKeys
                    let mem = memActive m
                        k = if skipN > maxBound - limitN then maxBound else skipN + limitN
                        topK = isJust lim && not distinct && not distinctOn
                        heapLane = mem && laneSort && topK && not collatedSort
                        survBytes ks vals
                          | laneSort = rowBytesMasked relMask vals
                          | otherwise = rowBytesMasked relMask vals + appendedOrder ks
                    heapRef <- newIORef ([] :: [([Value], Int64)])
                    let offer ks vals
                          | k == 0 = pure ()
                          | otherwise = do
                              h <- readIORef heapRef
                              let b = rowBytesMasked relMask vals
                              if fromIntegral (length h) < k
                                then admitBytes m "top-k row" b >> writeIORef heapRef (h ++ [(ks, b)])
                                else do
                                  -- the worst retained row: the greatest key, the latest among equals
                                  let wi = foldl (\bi i -> if sortKeyCmp dirs (fst (h !! i)) (fst (h !! bi)) /= LT then i else bi) 0 [1 .. length h - 1]
                                      (wk, wb) = h !! wi
                                  when (sortKeyCmp dirs ks wk == LT) $ do
                                    admitBytes m "top-k row" b
                                    releaseBytes m "top-k evicted" wb
                                    writeIORef heapRef (take wi h ++ drop (wi + 1) h ++ [(ks, b)])
                        survivor ks vals
                          | not mem = pure ()
                          | heapLane = offer ks vals
                          | laneSort = do
                              admitBytes m "sort row" (rowBytesMasked relMask vals)
                              modifyIORef' relHeldRef (+ rowBytesMasked relMask vals)
                          | laneEager = do
                              admitBytes m "order value" (appendedOrder ks)
                              modifyIORef' relHeldRef (+ appendedOrder ks)
                          | otherwise = pure ()
                    source m $ \vals -> do
                      setFrame pf vals
                      ok <- passes m
                      when ok $ do
                        if distinct
                          then do
                            pv <- atStage m (Just (prDistinct probes)) (mapM (\p -> exRun p m) projections)
                            ks <- atStage m (Just (prSort probes)) $ do
                              ks <- mapM (\k' -> exRun k' m) orderKeys
                              mapM_ (\(k', e) -> chargeSortKey m e k') (zip ks orderKeys)
                              pure ks
                            survivor ks vals
                            modifyIORef' acc ((ks, vals, Just pv) :)
                          else do
                            ks <- atStage m (Just (prSort probes)) $ do
                              ks <- mapM (\k' -> exRun k' m) orderKeys
                              mapM_ (\(k', e) -> chargeSortKey m e k') (zip ks orderKeys)
                              pure ks
                            survivor ks vals
                            modifyIORef' acc ((ks, vals, Nothing) :)
                      pure True
                    rows0 <- reverse <$> readIORef acc
                    -- a collated sort decorates its rows while it sorts; a collated top-k selection
                    -- decorates only the rows its heap retains (memory.md §6.8)
                    let collatedTopK = mem && topK && collatedSort && (laneSort || laneEager)
                    sorted0 <- atStage m (Just (prSort probes)) ((if collatedTopK then sortRows else sortRowsMem) m orderKeys dirs rows0)
                    when heapLane $ readIORef heapRef >>= \h -> modifyIORef' relHeldRef (+ sum (map snd h))
                    -- a top-k selection over a buffer releases it and re-reserves the rows it keeps
                    when (mem && topK && ((laneSort && collatedSort) || laneEager)) $ do
                      let keptRows = take (fromIntegral (min k (fromIntegral (length sorted0)))) sorted0
                          all' = sum [survBytes ks v | (ks, v, _) <- sorted0]
                          keptB = sum [survBytes ks v | (ks, v, _) <- keptRows]
                      releaseBytes m "top-k input" all'
                      when collatedTopK $ topKDecorations m orderKeys dirs k rows0
                      admitBytes m "top-k kept" keptB
                      modifyIORef' relHeldRef (\x -> x - all' + keptB)
                    -- DISTINCT ON keeps each group's first sorted row (grammar.md §11.1); the
                    -- dedup compare is unmetered
                    let sorted = if distinctOn then dedupOn dedupN sorted0 else sorted0
                    when (mem && laneEager && distinctOn) $ do
                      let dropped = sum [survBytes ks v | (ks, v, _) <- sorted0] - sum [survBytes ks v | (ks, v, _) <- sorted]
                      releaseBytes m "distinct on drop" dropped
                      modifyIORef' relHeldRef (subtract dropped)
                    if distinct
                      then do
                        seenHeld <- newIORef 0
                        rows <- atStage m (Just (prDistinct probes)) $ do
                          seen <- newIORef []
                          fmap catMaybes . forM sorted $ \(_, _, Just pv) -> do
                            mapM_ (\v -> chargeN m (payload v * costHashKey)) pv
                            sn <- readIORef seen
                            if any (rowEq pv) sn
                              then pure Nothing
                              else do
                                distinctKeep m seenHeld pv
                                writeIORef seen (pv : sn) >> pure (Just pv)
                        distinctDone m seenHeld
                        emitIdentity m out rows
                      else do
                        let window = take (fromIntegral (min limitN (fromIntegral (length sorted)))) (drop (fromIntegral skipN) sorted)
                        forM_' window $ \(_, vals, _) -> do
                          setFrame pf vals
                          produce m out
      forM_' xs f = let go [] = pure (); go (x : rest) = do { c <- f x; when c (go rest) } in go xs
      -- a DISTINCT pass's first occurrence: its dedup entry, then its row (memory.md §6.2, §5.1)
      distinctKeep m seenHeld pv = when (memActive m) $ do
        admitBytes m "distinct entry" (entryBytes pv)
        modifyIORef' seenHeld (+ entryBytes pv)
        admitBytes m "distinct row" (rowBytes pv)
      -- the pass completes: its entries and its input (the post-WHERE rows) are released
      distinctDone m seenHeld = when (memActive m) $ do
        readIORef seenHeld >>= releaseBytes m "distinct entries"
        readIORef relHeldRef >>= releaseBytes m "post-WHERE rows"
        writeIORef relHeldRef 0
      -- an identity emission: rows outside the window are discarded; each kept row leaves as it is
      -- yielded (memory.md §5.3)
      emitIdentity m out rows = do
        limitN <- evalBound m lim maxBound "2201W"
        skipN <- evalBound m off 0 "2201X"
        let start = fromIntegral (min (fromIntegral skipN) (fromIntegral (length rows) :: Integer))
            window = take (fromIntegral (min limitN (fromIntegral (length rows)))) (drop start rows)
        releaseRows m "distinct outside window" (take start rows ++ drop (start + length window) rows)
        forM_' window $ \pv -> chargeN m costRowProduced >> releaseRows m "distinct row yielded" [pv] >> out pv
      appendedOrder ks = sum [valueBytes kv | (kv, e) <- zip ks orderKeys, not (bareColumn e)]
      -- the public pull lane (Go pullStreamingScanEligible): one base table read by a full or PK
      -- bounded scan, no join or window, and a window or computed projection that streams
      pullAccess ph = case cBound (phCand ph) of
        BFull -> not (cSibling (phCand ph))
        BPk {} -> True
        _ -> False
      streaming = case (joinChoice, phys) of
        (Nothing, Just ph)
          | isNothing winStage && null (selDistinctOn sel) && not (selDistinct sel) && pullAccess ph ->
              if null (selOrder sel)
                then isJust lim || not (all bareColumn projections)
                else case phOrder ph of
                  OrdPk _ -> True
                  _ -> False
        _ -> False
  ranOnce <- newIORef False
  let runMem m out
        | not (memActive m) = run m out
        | laneColumnar = do
            -- the columnar projection lane: the gathered lanes (the surviving records' projected
            -- values) are reserved once the gather completes, released when emission completes
            buf <- newIORef []
            run m (\row -> modifyIORef' buf (row :) >> pure True)
            rows <- reverse <$> readIORef buf
            let gathered = sum (map keyBytes rows)
            admitBytes m "columnar lanes" gathered
            let go [] = pure ()
                go (x : xs) = do
                  c <- out x
                  when c (go xs)
            go rows
            releaseBytes m "columnar lanes" gathered
        | otherwise = do
            writeIORef relHeldRef 0
            run m out
            -- the relation buffer is released after the last output row
            readIORef relHeldRef >>= releaseBytes m "relation buffer"
  pure (Plan names types colls (firstRun ranOnce (staged (Just (prTop probes)) runMem)) (fmap (attachProbes probes) explainNode) streaming)

  where
    reverseRun rl m sink = do
      rows <- collectRel rl m
      let go [] = pure ()
          go (x : xs) = do
            c <- sink x
            when c (go xs)
      go (reverse rows)

-- | DISTINCT ON over sorted rows: a row survives when its first n keys differ (NULL-safe, by sort
-- equality) from the previous survivor's.
dedupOn :: Int -> [([Value], a, b)] -> [([Value], a, b)]
dedupOn n = go Nothing
  where
    go _ [] = []
    go prev (r@(ks, _, _) : rest) =
      let k = take n ks
       in case prev of
            Just p | and (zipWith same p k) -> go prev rest
            _ -> r : go (Just k) rest
    same a b = (isNull a && isNull b) || (not (isNull a) && not (isNull b) && compareValues a b == EQ)

-- | DISTINCT ON planning (grammar.md §11.1): the ON keys resolve like ORDER BY keys; the ORDER BY
-- keys matching ON keys must lead; unmatched ON keys append as ASC sort keys. Returns the
-- effective sort (syntax, keys, directions) and the dedup key count.
distinctOnPlan :: Resolver -> (Expr -> Expr) -> [Item] -> [String] -> Select -> [Expr] -> [Expression] -> IO (Maybe ([Expr], [Expression], [Order], Int))
distinctOnPlan r subW items names sel orderSyntax orderKeys
  | null (selDistinctOn sel) = pure Nothing
  | otherwise = do
      let rename e = case errCode e of
            "42P10" -> e {errMessage = replacePrefix "ORDER BY position" "DISTINCT ON position" (errMessage e)}
            "42702" -> e {errMessage = replacePrefix "ORDER BY" "DISTINCT ON" (errMessage e)}
            _ -> e
          replacePrefix a b msg = if take (length a) msg == a then b ++ drop (length a) msg else msg
      onSyntax <- orderKeyExprs r items names [Order e False Nothing | e <- selDistinctOn sel] `catch` (throwIO . rename)
      onKeys <- forM onSyntax $ \k -> do
        e <- resolve r (subW k) Nothing
        when (incomparable (exType e)) $ throwIO (undefinedFunction ("could not identify an equality operator for type " ++ typeName (exType e)))
        either throwIO pure (requireComparable (exType e))
        pure e
      let ons = zip onSyntax onKeys
          ords = zip3 orderSyntax orderKeys (selOrder sel)
          match (sx, ex) (sy, ey) = case (exNode ex, exNode ey) of
            (NColumn i, NColumn j) | isNothing (exFolded ex), isNothing (exFolded ey) -> i == j
            _ -> stripParen sx == stripParen sy
          stripParen e = case e of
            Paren x -> stripParen x
            _ -> e
          matchesOn (sx, ex, _) = any (match (sx, ex)) ons
          mustMatch = throwIO (sqlError "42P10" "SELECT DISTINCT ON expressions must match initial ORDER BY expressions")
          -- the leading run of ORDER BY keys matching ON keys; a match after a miss is an error
          walk [] run _ = pure run
          walk (o : rest) run missed
            | matchesOn o = if missed then mustMatch else walk rest (run + 1) False
            | otherwise = walk rest run True
      run <- walk ords 0 False
      let missedAny = run < length ords
          covered (sx, ex) = any (\(sy, ey, _) -> match (sx, ex) (sy, ey)) ords
          uncovered = foldl (\acc k -> if covered k || any (match k) acc then acc else acc ++ [k]) [] ons
      when (missedAny && not (null uncovered)) mustMatch
      let effSyntax = orderSyntax ++ map fst uncovered
          effKeys = orderKeys ++ map snd uncovered
          effDirs = selOrder sel ++ [Order sx False Nothing | (sx, _) <- uncovered]
      pure (Just (effSyntax, effKeys, effDirs, run + length uncovered))

rowEq :: [Value] -> [Value] -> Bool
rowEq a b = length a == length b && and (zipWith valuesEqual a b)

chargeSortKey :: Meter -> Expression -> Value -> IO ()
chargeSortKey m e v
  | isNull v = pure ()
  | otherwise = do
      coll <- keyCollation m e
      case coll of
        -- a collated key charges collate per code point instead of sort_key (cost.md §3)
        Just _ -> chargeN m (codepointsOf v * costCollate)
        Nothing -> do
          let p = payload v
          when (p > 0) $ chargeN m (p * costSortKey)
  where
    codepointsOf x = case vDatum x of
      DText _ -> fromIntegral (length (cmpText x))
      DArray a -> sum [codepointsOf y | y <- arrElems a, not (isNull y)]
      _ -> 0

-- | A sort or grouping target needs one collation (collation.md §1): an implicit conflict is 42P21
-- at plan time; a conflict a set operation's column passed on is 42P22.
sortTarget :: Expression -> IO ()
sortTarget e = when (cConflict (exColl e) && collatable (exType e)) $
  if cInheritedMissing (exColl e)
    then throwIO (sqlError "42P22" "could not determine which collation to use for string comparison")
    else throwIO (sqlError "42P21" "collation mismatch between implicit collations")

-- | The non-C collation a sort key expression orders by (collation.md §7).
keyCollation :: Meter -> Expression -> IO (Maybe JC.Collation)
keyCollation m e = case Jed.Expr.cName (exColl e) of
  Just n | n /= "C", collatableKey (exType e) -> Just <$> throwR (envCollation (mEnv m) n)
  _ -> pure Nothing
  where
    collatableKey t = collatable t

-- | A collated key value as its UCA sort key (bytes), element-wise for an array.
decorateKey :: JC.Collation -> Value -> IO Value
decorateKey c v = case (vDatum v, JC.colSortKey c) of
  (DText _, Just key) -> vBytes <$> throwR (key (cmpText v))
  -- a collated array keys as ONE bytea (memory.md §6.8, encoding.md §2.14): each present element
  -- 0x01 ‖ its sort key, a NULL 0x02, the terminator, then ndim and per dimension len and lb
  (DArray a, Just key) -> do
    es <- forM (arrElems a) $ \x -> if isNull x then pure (B.singleton 2) else B.cons 1 <$> throwR (key (cmpText x))
    let be4 n = B.pack [fromIntegral ((n `div` (256 ^ i)) `mod` 256) | i <- [3, 2, 1, 0 :: Int]]
        u32 n = be4 (toInteger n)
        i32 n = be4 ((toInteger n + 2 ^ (31 :: Int)) `mod` 2 ^ (32 :: Int))
        suffix = B.cons (fromIntegral (length (arrDims a))) (B.concat [u32 d <> i32 l | (d, l) <- zip (arrDims a) (arrLower a)])
    pure (vBytes (B.concat es <> B.singleton 0 <> suffix))
  _ -> pure v

-- | Stable sort by keys with per-key direction and NULL placement (NULLs last ascending); a
-- collated key sorts by its sort key (decorated once per row).
-- | An eager collated sort (memory.md §6.8): each row's collated keys are reserved as its sort
-- keys are built, all released once the rows are sorted.
sortRowsMem :: Meter -> [Expression] -> [Order] -> [([Value], a, b)] -> IO [([Value], a, b)]
sortRowsMem m keys ords rows = do
  colls <- mapM (keyCollation m) keys
  if not (memActive m) || all isNothing colls
    then sortRows m keys ords rows
    else do
      bytes <- forM rows $ \(ks, _, _) -> do
        b <- decorationBytes colls ks
        admitBytes m "collation decoration" b
        pure b
      r <- sortRows m keys ords rows
      releaseBytes m "collation decorations" (sum bytes)
      pure r

-- | sort_key_bytes: VALUE plus the key's length per non-NULL collated key.
decorationBytes :: [Maybe JC.Collation] -> [Value] -> IO Int64
decorationBytes colls ks = fmap sum . forM (zip ks (colls ++ repeat Nothing)) $ \(k, c) -> case c of
  Just cc | not (isNull k) -> valueBytes <$> decorateKey cc k
  _ -> pure 0

-- | A collated top-k heap's decorations (memory.md §6.8): a retained row reserves its sort keys, an
-- evicted row's are released after its replacement's, the rest once the heap is sorted.
topKDecorations :: Meter -> [Expression] -> [Order] -> Int64 -> [([Value], a, b)] -> IO ()
topKDecorations m keys ords k rows = when (k > 0) $ do
  colls <- mapM (keyCollation m) keys
  heap <- newIORef ([] :: [([Value], Int64)])
  forM_ rows $ \(ks, _, _) -> do
    dk <- forM (zip ks (colls ++ repeat Nothing)) $ \(v, c) -> maybe (pure v) (\cc -> if isNull v then pure v else decorateKey cc v) c
    b <- decorationBytes colls ks
    h <- readIORef heap
    if fromIntegral (length h) < k
      then admitBytes m "top-k decoration" b >> writeIORef heap (h ++ [(dk, b)])
      else do
        let wi = foldl (\bi i -> if sortKeyCmp ords (fst (h !! i)) (fst (h !! bi)) /= LT then i else bi) 0 [1 .. length h - 1]
            (wk, wb) = h !! wi
        when (sortKeyCmp ords dk wk == LT) $ do
          admitBytes m "top-k decoration" b
          releaseBytes m "top-k evicted decoration" wb
          writeIORef heap (take wi h ++ drop (wi + 1) h ++ [(dk, b)])
  readIORef heap >>= releaseBytes m "top-k decorations" . sum . map snd

-- | The ORDER BY comparison over evaluated keys (direction and NULL placement per key).
sortKeyCmp :: [Order] -> [Value] -> [Value] -> Ordering
sortKeyCmp ords ka kb = mconcat (zipWith3 one ords ka kb)
  where
    one o a b =
      let nullsFirst = fromMaybe (oDesc o) (oNullsFirst o)
       in case (isNull a, isNull b) of
            (True, True) -> EQ
            (True, False) -> if nullsFirst then LT else GT
            (False, True) -> if nullsFirst then GT else LT
            _ -> let c = compareValues a b in if oDesc o then invert c else c
    invert LT = GT
    invert GT = LT
    invert EQ = EQ

sortRows :: Meter -> [Expression] -> [Order] -> [([Value], a, b)] -> IO [([Value], a, b)]
sortRows m keys ords rows0 = do
  colls <- mapM (keyCollation m) keys
  if all isNothing colls
    then pure (sortBy cmp rows0)
    else do
      decorated <- forM rows0 $ \r@(ks, _, _) -> do
        ks' <- forM (zip ks (colls ++ repeat Nothing)) $ \(k, c) -> maybe (pure k) (\cc -> if isNull k then pure k else decorateKey cc k) c
        pure (ks', r)
      pure (map snd (sortBy (\(a, _) (b, _) -> cmp (a, (), ()) (b, (), ())) decorated))
  where
    cmp (ka, _, _) (kb, _, _) = mconcat (zipWith3 one ords ka kb)
    one o a b =
      let nullsFirst = fromMaybe (oDesc o) (oNullsFirst o)
       in case (isNull a, isNull b) of
            (True, True) -> EQ
            (True, False) -> if nullsFirst then LT else GT
            (False, True) -> if nullsFirst then GT else LT
            _ -> let c = compareValues a b in if oDesc o then invert c else c
    invert LT = GT
    invert GT = LT
    invert EQ = EQ

-- Aggregation ------------------------------------------------------------------------------------

data AggSpec = AggSpec
  { agName :: String
  , agArg :: Maybe Expression -- ^ Nothing for count(*)
  , agDistinct :: Bool
  , agFilter :: Maybe Expression
  , agType :: SqlType
  , agExtra :: Maybe Expression -- ^ string_agg delimiter / an object aggregate's value
  , agOrder :: [(Expression, Order)] -- ^ the in-aggregate ORDER BY keys (aggregates.md §22)
  }

data AggState = AggState {asCount :: !Integer, asValue :: Maybe Value, asSeen :: [Value], asList :: [Value], asBuf :: [([Value], Value, Maybe Value)], asDistinct :: [Value], asStat :: StatAcc}

-- | A statistical aggregate's moments (aggregates.md §23): exact (N, Σx, Σx²), float8_accum's
-- (N, Σx, Sxx), or float8_regr_accum's (N, Σx, Sxx, Σy, Syy, Sxy).
data StatAcc = SNone | SExact Integer Decimal Decimal | SFloat Double Double Double | SPair Double Double Double Double Double Double

emptyAgg :: AggState
emptyAgg = AggState 0 Nothing [] [] [] [] SNone

osaNames, hypotheticalNames :: [String]
osaNames = ["mode", "percentile_cont", "percentile_disc"]
hypotheticalNames = ["rank", "dense_rank", "percent_rank", "cume_dist"]

statOne, statTwo, bitAggs :: [String]
statOne = ["var_pop", "var_samp", "variance", "stddev_pop", "stddev_samp", "stddev"]
statTwo = ["covar_pop", "covar_samp", "corr", "regr_count", "regr_avgx", "regr_avgy", "regr_sxx", "regr_syy", "regr_sxy", "regr_slope", "regr_intercept", "regr_r2"]
bitAggs = ["bit_and", "bit_or", "bit_xor"]

floatOverflow :: SqlError
floatOverflow = sqlError "22003" "value out of range: overflow"

isInfD :: Double -> Bool
isInfD x = isInfinite x

-- | float8_accum's Youngs-Cramer update.
floatAccum :: (Double, Double, Double) -> Double -> Either SqlError (Double, Double, Double)
floatAccum (n, sx, sxx) x =
  let n' = n + 1
      sx' = sx + x
   in if n > 0
        then
          let t = x * n' - sx'
              sxx' = sxx + t * t / (n' * n)
           in if isInfD sx' || isInfD sxx'
                then if not (isInfD sx) && not (isInfD x) then Left floatOverflow else Right (n', sx', 0 / 0)
                else Right (n', sx', sxx')
        else Right (n', sx', if isNaN x || isInfD x then 0 / 0 else sxx)

-- | float8_regr_accum's two-variable update over (x, y).
regrAccum :: (Double, Double, Double, Double, Double, Double) -> Double -> Double -> Either SqlError (Double, Double, Double, Double, Double, Double)
regrAccum (n, sx, sxx, sy, syy, sxy) x y =
  let n' = n + 1
      sx' = sx + x
      sy' = sy + y
   in if n > 0
        then do
          let tx = x * n' - sx'
              ty = y * n' - sy'
              sc = 1 / (n' * n)
              sxx1 = sxx + tx * tx * sc
              syy1 = syy + ty * ty * sc
              sxy1 = sxy + tx * ty * sc
          sxx' <- if isInfD sx' || isInfD sxx1 then (if not (isInfD sx) && not (isInfD x) then Left floatOverflow else Right (0 / 0)) else Right sxx1
          syy' <- if isInfD sy' || isInfD syy1 then (if not (isInfD sy) && not (isInfD y) then Left floatOverflow else Right (0 / 0)) else Right syy1
          sxy' <- if isInfD sxy1 then (if not (isInfD sx) && not (isInfD x) && not (isInfD sy) && not (isInfD y) then Left floatOverflow else Right (0 / 0)) else Right sxy1
          Right (n', sx', sxx', sy', syy', sxy')
        else
          let badX = isNaN x || isInfD x
              badY = isNaN y || isInfD y
              nan = 0 / 0
           in Right (n', sx', if badX then nan else sxx, sy', if badY then nan else syy, if badX || badY then nan else sxy)

aggResultType :: String -> SqlType -> IO SqlType
aggResultType name t = case name of
  "count" -> pure tI64
  "sum"
    | tKind t `elem` [KI16, KI32] -> pure tI64
    | tKind t `elem` [KI64, KDecimal] -> pure tDecimal
    | isFloat t || tKind t == KInterval -> pure t
    | otherwise -> bad
  "avg"
    | isInteger t || tKind t == KDecimal -> pure tDecimal
    | isFloat t -> pure tF64
    | tKind t == KInterval -> pure tInterval
    | otherwise -> bad
  _ | name `elem` ["min", "max"] -> do
    either throwIO pure (requireComparable t)
    pure (withoutModifiers t)
  _ | name `elem` ["bool_and", "bool_or", "every"] -> if tKind t == KBool then pure tBool else bad
  _ | name `elem` bitAggs -> if isInteger t then pure t else bad
  _ | name `elem` statOne -> if isInteger t || tKind t == KDecimal then pure tDecimal else if isFloat t then pure tF64 else bad
  "regr_count" -> if numericT t then pure tI64 else bad
  _ | name `elem` statTwo -> if numericT t then pure tF64 else bad
  "string_agg" -> pure (if tKind t == KUnknown then tText else t)
  -- an untyped NULL matches both the element and the array form (array-functions.md)
  "array_agg" | tKind t == KUnknown -> throwIO (sqlError "42725" "function array_agg(unknown) is not unique")
  "array_agg" -> pure (if tKind t == KArray then t else tArray t)
  n | n `elem` jsonAggregates -> do
    when (tKind t == KJson && "json_agg" `isPrefixOf` n) $ pure ()
    pure (if take 5 n == "jsonb" then tJsonb else tJson)
  _ -> bad
  where
    bad = throwIO (undefinedFunction ("function " ++ name ++ "(" ++ typeName t ++ ") does not exist"))
    numericT x = isInteger x || isFloat x || tKind x == KDecimal

accumulate :: Meter -> AggSpec -> AggState -> Value -> Maybe Value -> IO AggState
accumulate m spec st v extra = acc0
  where
    -- the first decimal fold charges the `+` formula against the zero accumulator (cost.md §3)
    firstFold t = do
      when (tKind t == KDecimal) $
        decimalWork m "+" (decFromInteger 0) (if isInteger (vType v) then decFromInteger (toInteger (intOf v)) else decOf v)
      castValue Nothing v t
    acc0 = accumulate' m spec st v extra firstFold

accumulate' :: Meter -> AggSpec -> AggState -> Value -> Maybe Value -> (SqlType -> IO Value) -> IO AggState
accumulate' m spec st v extra firstFold = case agName spec of
  n | n `elem` jsonAggregates -> pure st {asList = asList st ++ [v], asSeen = asSeen st ++ [fromMaybe (nullOf tUnknown) extra]}
  "count" -> pure st {asCount = asCount st + (if isNull v then 0 else 1)}
  "array_agg" -> do
    when (maybe False (\a -> tKind (exType a) == KArray) (agArg spec)) $
      checkArrayInput (listToMaybe (asList st)) v
    pure st {asList = asList st ++ [v]}
  _ | isNull v -> pure st
  -- a host aggregate's strict transition (extensibility.md §4.2.3 "Folding")
  n | Just h <- hostAggOf m n ->
    if asCount st == 0 && isNothing (haInitial h)
      then pure st {asValue = Just v, asCount = 1}
      else case if asCount st == 0 then haInitial h else asValue st of
        Nothing -> pure st {asCount = 1, asValue = Nothing}
        Just s0 | isNull s0 -> pure st {asCount = 1, asValue = Nothing}
        Just s0 -> do
          chargeN m (fromIntegral (haCost h))
          guard m
          ns <- either (\(c, msg) -> throwIO (sqlError c msg)) pure (haStep h s0 [v] >>= hostResultCheck)
          pure st {asCount = 1, asValue = if isNull ns then Nothing else Just ns}
  "sum" -> do
    nv <- case asValue st of
      Nothing -> firstFold (agType spec)
      Just acc -> addValues m (agType spec) acc v
    pure st {asValue = Just nv, asCount = asCount st + 1}
  "avg" -> do
    let sumT = if isFloat (agType spec) then tF64 else if tKind (agType spec) == KInterval then tInterval else tDecimal
    nv <- case asValue st of
      Nothing -> firstFold sumT
      Just acc -> addValues m sumT acc v
    pure st {asValue = Just nv, asCount = asCount st + 1}
  n | n `elem` ["min", "max"] -> case asValue st of
    Nothing -> pure st {asValue = Just v}
    Just acc -> do
      -- under the argument's collation, unmetered (collation.md §1)
      coll <- maybe (pure Nothing) (keyCollation m) (agArg spec)
      -- a decimal fold is an unmetered Value compare; text/bpchar/bytea meter as GREATEST/LEAST
      -- do (cost.md "Aggregate folds")
      o <- case coll of
        Just c -> do
          when (tKind (vType v) `elem` [KText, KBpchar]) $ chargeN m (fromIntegral (length (cmpText v) + length (cmpText acc)) * costCollate)
          compareValues <$> decorateKey c v <*> decorateKey c acc
        Nothing
          | tKind (vType v) `elem` [KText, KBpchar, KBytea] || (isHost (vType v) && maybe False ((== HcVarbytes) . hiClass) (tHost (vType v))) -> compareM m v acc
          | otherwise -> pure (compareValues v acc)
      pure st {asValue = Just (if (n == "min" && o == LT) || (n == "max" && o == GT) then v else acc)}
  n | n `elem` ["bool_and", "every"] -> pure st {asValue = Just (vBool (boolOf v && maybe True boolOf (asValue st)))}
  "bool_or" -> pure st {asValue = Just (vBool (boolOf v || maybe False boolOf (asValue st)))}
  "string_agg" -> pure st {asList = asList st ++ [v], asSeen = asSeen st ++ [fromMaybe (nullOf tText) extra]}
  n | n `elem` bitAggs -> do
    let op = case n of
          "bit_and" -> (.&.)
          "bit_or" -> (.|.)
          _ -> xor
    pure st {asValue = Just (maybe v (\acc -> Value (vType v) (DInt (intOf acc `op` intOf v))) (asValue st))}
  n | n `elem` statOne ->
    if isFloat (vType v)
      then do
        let (n0, sx, sxx) = case asStat st of
              SFloat a b c -> (a, b, c)
              _ -> (0, 0, 0)
        (a, b, c) <- either throwIO pure (floatAccum (n0, sx, sxx) (floatOf v))
        pure st {asStat = SFloat a b c}
      else do
        let x = if isInteger (vType v) then decFromInteger (toInteger (intOf v)) else decOf v
            (cnt, sx, sx2) = case asStat st of
              SExact a b c -> (a, b, c)
              _ -> (0, decZero 0, decZero 0)
            sq = decMulUncapped x x
        decimalWork m "*" x x
        decimalWork m "+" sx x
        decimalWork m "+" sx2 sq
        pure st {asStat = SExact (cnt + 1) (decAddUncapped sx x) (decAddUncapped sx2 sq)}
  n | n `elem` statTwo -> case extra of
    Just xv | not (isNull xv) -> do
      let toD w = if isFloat (vType w) then pure (floatOf w) else floatOf <$> castValue Nothing w tF64
      y <- toD v
      x <- toD xv
      let cur = case asStat st of
            SPair a b c d e f -> (a, b, c, d, e, f)
            _ -> (0, 0, 0, 0, 0, 0)
      (a, b, c, d, e, f) <- either throwIO pure (regrAccum cur x y)
      pure st {asStat = SPair a b c d e f}
    _ -> pure st
  _ -> pure st

addValues :: Meter -> SqlType -> Value -> Value -> IO Value
addValues m t acc v = case tKind t of
  KI64 -> do
    let s = toInteger (intOf acc) + toInteger (intOf v)
    either throwIO pure (valueOfInteger tI64 s)
  KDecimal -> do
    let dv = if isInteger (vType v) then decFromInteger (toInteger (intOf v)) else decOf v
    decimalWork m "+" (decOf acc) dv
    d <- either throwIO pure (decChecked (decAddUncapped (decOf acc) dv))
    pure (vDec d)
  KF64 -> pure (vFloat t (floatOf acc + floatOf v))
  KF32 -> pure (vFloat t (floatNarrow (floatOf acc + floatOf v)))
  _ -> pure acc
  where
    _ = m

-- | An untyped literal aggregate argument reads as text (an untyped NULL stays unknown).
textIfUnknown :: Resolver -> Expr -> Expression -> IO Expression
textIfUnknown r syn e
  | tKind (exType e) == KUnknown && not (isNullLit syn) = resolve r syn (Just tText)
  | otherwise = pure e

-- | Fold an ordered aggregate's buffered rows in key order, then finalize (aggregates.md §22).
finalizeAggM :: Meter -> AggSpec -> AggState -> IO Value
finalizeAggM m spec st0 = do
  st <-
    if null (agOrder spec)
      then pure st0
      else do
        sorted <- sortRows m (map fst (agOrder spec)) (map snd (agOrder spec)) [(ks, v, x) | (ks, v, x) <- asBuf st0]
        foldM (\acc (_, v, x) -> accumulate m spec acc v x) st0 {asBuf = []} sorted
  case hostAggOf m (agName spec) of
    Just h -> do
      let state = if asCount st == 0 then haInitial h else asValue st
      case state of
        Just sv | not (isNull sv) -> case haFinal h of
          Just f -> either (\(c, msg) -> throwIO (sqlError c msg)) pure (f sv >>= hostResultCheck)
          Nothing -> pure sv
        _ -> pure (nullOf (haResult h))
    Nothing -> finalizeNonHost m spec st

-- | A host kernel's value checked as a host function's result is (host-types.md §2.1).
hostResultCheck :: Value -> Either (String, String) Value
hostResultCheck v = if isHost (vType v) && not (isNull v) then hostCheck v else Right v

finalizeNonHost :: Meter -> AggSpec -> AggState -> IO Value
finalizeNonHost m spec st =
  if agName spec `elem` jsonAggregates
    then do
      -- the aggregate nests each input one level deeper (json.md §6.4)
      out <- finalizeJsonAgg m spec st
      out <$ either throwIO pure (checkValueDepth out)
    else finalizeAgg spec st

-- | An ordered-set or hypothetical-set aggregate's finalize over its buffered keys (aggregates.md
-- §13, §17–§19); unmetered.
finalizeOrderedSet :: Meter -> AggSpec -> AggState -> [Value] -> IO Value
finalizeOrderedSet m spec st dvs = do
  sorted <- sortRows m (map fst (agOrder spec)) (map snd (agOrder spec)) (asBuf st)
  let keysOf = [ks | (ks, _, _) <- sorted]
      vals = [k | (k : _) <- keysOf, not (isNull k)]
      n = length vals
      name = agName spec
      nul = nullOf (agType spec)
      elemT = maybe (agType spec) id (if tKind (agType spec) == KArray then tElement (agType spec) else Nothing)
  case name of
    "mode"
      | null vals -> pure nul
      | otherwise -> do
          let groups = foldl (\acc v -> case acc of
                ((w, c) : rest) | valuesEqual w v -> (w, c + 1) : rest
                _ -> (v, 1 :: Int) : acc) [] vals
              best = foldl (\b g -> if snd g > snd b then g else b) (last groups) (reverse groups)
          pure (fst best)
    _ | name `elem` ["percentile_cont", "percentile_disc"] -> do
      let fraction = head dvs
          one p = do
            pd <- floatOf <$> castValue Nothing p tF64
            when (isNaN pd || pd < 0 || pd > 1) $ throwIO (sqlError "22003" ("percentile value " ++ renderValue utcZone p ++ " is not between 0 and 1"))
            pure pd
          compute pd
            | name == "percentile_disc" =
                let rownum = ceiling (pd * fromIntegral n) :: Integer
                    idx = max 0 (fromInteger rownum - 1)
                 in pure (vals !! min (n - 1) idx)
            | tKind elemT == KInterval = do
                let pos = pd * fromIntegral (n - 1)
                    first = floor pos :: Int
                    second = ceiling pos :: Int
                if first == second
                  then pure (vals !! first)
                  else do
                    let lo = ivOf (vals !! first)
                        hi = ivOf (vals !! second)
                        diff = Interval (ivMonths hi - ivMonths lo) (ivDays hi - ivDays lo) (ivMicros hi - ivMicros lo)
                    scaled <- either throwIO pure (intervalScale diff (toRational (pos - fromIntegral first)))
                    pure (Value tInterval (DInterval (Interval (ivMonths lo + ivMonths scaled) (ivDays lo + ivDays scaled) (ivMicros lo + ivMicros scaled))))
            | otherwise = do
                fs <- mapM (\v -> floatOf <$> castValue Nothing v tF64) vals
                let pos = pd * fromIntegral (n - 1)
                    first = floor pos :: Int
                    second = ceiling pos :: Int
                    lo = fs !! first
                    hi = fs !! second
                pure (vFloat tF64 (if first == second then lo else lo + ((pos - fromIntegral first) * (hi - lo))))
      case vDatum fraction of
        DNull -> pure nul
        DArray arr -> do
          ps <- mapM (\p -> if isNull p then pure Nothing else Just <$> one p) (arrElems arr)
          if n == 0
            then pure nul
            else do
              rs <- mapM (maybe (pure (nullOf elemT)) compute) ps
              pure (vArray (agType spec) arr {arrElems = rs})
        _ -> do
          pd <- one fraction
          if n == 0 then pure nul else compute pd
    _ -> do
      -- hypothetical-set: the direct arguments are the hypothetical row
      let ords = map snd (agOrder spec)
          cmpRow a b = mconcat (zipWith3 cmpKey ords a b)
          cmpKey o a b =
            let nullsFirst = fromMaybe (oDesc o) (oNullsFirst o)
             in case (isNull a, isNull b) of
                  (True, True) -> EQ
                  (True, False) -> if nullsFirst then LT else GT
                  (False, True) -> if nullsFirst then GT else LT
                  _ -> let c = compareValues a b in if oDesc o then (case c of LT -> GT; GT -> LT; EQ -> EQ) else c
          total = length keysOf
          before = [ks | ks <- keysOf, cmpRow ks dvs == LT]
          rank = 1 + length before
          dense = 1 + length (foldl (\acc ks -> if any (\x -> cmpRow x ks == EQ) acc then acc else ks : acc) [] before)
          notAfter = length [() | ks <- keysOf, cmpRow ks dvs /= GT]
      pure $ case name of
        "rank" -> vInt tI64 (fromIntegral rank)
        "dense_rank" -> vInt tI64 (fromIntegral dense)
        "percent_rank" -> vFloat tF64 (if total == 0 then 0 else fromIntegral (rank - 1) / fromIntegral total)
        _ -> vFloat tF64 (fromIntegral (notAfter + 1) / fromIntegral (total + 1))
  where
    ivOf v = case vDatum v of
      DInterval i -> i
      _ -> Interval 0 0 0

-- | The JSON aggregates fold their inputs in order: one generated_row per folded input, plus the
-- timezone units of its rendering (json-sql-functions.md §4).
finalizeJsonAgg :: Meter -> AggSpec -> AggState -> IO Value
finalizeJsonAgg m spec st = do
  let n = agName spec
      jsonb = take 5 n == "jsonb"
      strict = "_strict" `isSuffixOf'` n
      unique = "_unique" `isInfixOf'` n
      pairs = zip (asList st) (asSeen st)
  if null (asList st)
    then pure (nullOf (agType spec))
    else
      if isObjectAgg n
        then do
          let live = [(k, v) | (k, v) <- pairs, not (strict && isNull v)]
          entries <- forM live $ \(k, v) -> do
            chargeN m costGeneratedRow
            guard m
            when (isNull k) $ throwIO (if jsonb then sqlError "22023" "field name must not be null" else sqlError "22004" "null value not allowed for object key")
            kt <- jsonbKeyText m k
            if jsonb then (\j -> (kt, Left j)) <$> jsonbImage m v else (\t -> (kt, Right t)) <$> jsonImage m v
          when unique $ do
            let ks = map fst entries
            forM_ (zip [0 :: Int ..] ks) $ \(i, k) -> when (k `elem` take i ks) $ throwIO (sqlError "22030" ("duplicate JSON object key value: \"" ++ k ++ "\""))
          if jsonb
            then pure (vJsonb (canonicalJson (JObject [(k, j) | (k, Left j) <- entries])))
            else pure (vJson ("{ " ++ intercalate ", " [quoteJsonString k ++ " : " ++ t | (k, Right t) <- entries] ++ " }"))
        else do
          let vals = [v | v <- asList st, not (strict && isNull v)]
          if False
            then pure (nullOf (agType spec))
            else
              if jsonb
                then do
                  js <- forM vals $ \v -> chargeN m costGeneratedRow >> guard m >> jsonbImage m v
                  pure (vJsonb (JArray js))
                else do
                  parts <- forM (zip [0 :: Int ..] vals) $ \(i, v) -> do
                    chargeN m costGeneratedRow
                    guard m
                    t <- jsonImage m v
                    let structured = not (isNull v) && (tKind (vType v) `elem` [KArray, KComposite, KRecord])
                    pure ((if i == 0 then "" else ", ") ++ (if structured && i > 0 then "\n " else "") ++ t)
                  pure (vJson ("[" ++ concat parts ++ "]"))
  where
    isSuffixOf' a b = reverse a == take (length a) (reverse b)
    isInfixOf' a b = any (\k -> take (length a) (drop k b) == a) [0 .. length b - length a]

finalizeAgg :: AggSpec -> AggState -> IO Value
finalizeAgg spec st = case agName spec of
  "count" -> pure (vInt tI64 (fromInteger (asCount st)))
  "avg" -> case asValue st of
    Nothing -> pure (nullOf (agType spec))
    Just s
      | isFloat (agType spec) -> pure (vFloat tF64 (floatOf s / fromInteger (asCount st)))
      | otherwise -> do
          d <- either throwIO pure (decDiv (decOf s) (decFromInteger (asCount st)))
          pure (vDec d)
  "string_agg" ->
    if null (asList st)
      then pure (nullOf (agType spec))
      else
        if tKind (agType spec) == KBytea
          then
            let bs v = case vDatum v of
                  DBytes b -> b
                  _ -> B.empty
             in pure (vBytes (B.concat (zipWith (\i v -> (if i == 0 then B.empty else bs (asSeen st !! i)) <> bs v) [0 :: Int ..] (asList st))))
          else pure (vText (concat (zipWith (\i v -> (if i == 0 then "" else textOf' (asSeen st !! i)) ++ textOf v) [0 :: Int ..] (asList st))))
  "array_agg"
    | null (asList st) -> pure (nullOf (agType spec))
    | maybe False (\a -> tKind (exType a) == KArray) (agArg spec) ->
        pure (stackArrayValues (agType spec) (asList st))
    | otherwise -> pure (vArray (agType spec) (arrayVector (asList st)))
  n | n `elem` statOne -> case asStat st of
    SNone -> pure nul
    SFloat cnt _ sxx
      | cnt == 0 || (sample n && cnt <= 1) -> pure nul
      | otherwise -> let var = sxx / (if sample n then cnt - 1 else cnt) in pure (vFloat tF64 (if root n then sqrt var else var))
    SExact cnt sx sx2
      | cnt == 0 || (sample n && cnt <= 1) -> pure nul
      | otherwise -> do
          let numer = decSub' (decMulUncapped (decFromInteger cnt) sx2) (decMulUncapped sx sx)
              den = decFromInteger (if sample n then cnt * (cnt - 1) else cnt * cnt)
          if dCoef numer <= 0
            then pure (vDec (Decimal 0 0))
            else do
              let rs = decDivisionScale numer den
              var <- either throwIO pure (decDivScale numer den rs)
              res <- if root n then either throwIO pure (decSqrtAtScale rs var >>= decChecked) else pure var
              pure (vDec res)
    _ -> pure nul
  "regr_count" -> pure (vInt tI64 (case asStat st of SPair cnt _ _ _ _ _ -> round cnt; _ -> 0))
  n | n `elem` statTwo -> case asStat st of
    SPair cnt sx sxx sy syy sxy
      | cnt == 0 -> pure nul
      | otherwise -> pure $ case n of
          "covar_pop" -> f (sxy / cnt)
          "covar_samp" -> if cnt < 2 then nul else f (sxy / (cnt - 1))
          "corr" -> if sxx == 0 || syy == 0 then nul else f (sxy / sqrt (sxx * syy))
          "regr_avgx" -> f (sx / cnt)
          "regr_avgy" -> f (sy / cnt)
          "regr_sxx" -> f sxx
          "regr_syy" -> f syy
          "regr_sxy" -> f sxy
          "regr_slope" -> if sxx == 0 then nul else f (sxy / sxx)
          "regr_intercept" -> if sxx == 0 then nul else f ((sy - sx * sxy / sxx) / cnt)
          _ -> if sxx == 0 then nul else if syy == 0 then f 1 else f ((sxy * sxy) / (sxx * syy))
    _ -> pure nul
  _ -> pure (fromMaybe (nullOf (agType spec)) (asValue st))
  where
    textOf' v = if isNull v then "" else textOf v
    nul = nullOf (agType spec)
    f = vFloat tF64
    sample n = n `elem` ["var_samp", "variance", "stddev_samp", "stddev"]
    root n = n `elem` ["stddev_pop", "stddev_samp", "stddev"]
    decSub' a b = decAddUncapped a (decNegate b)

planAggregate :: QCtx -> Select -> Rel -> Frame -> Resolver -> [Item] -> [String] -> Maybe Expression -> Maybe Prepared -> Maybe Expression -> Maybe Expression -> [Expr] -> IO Plan
planAggregate ctx sel rel frame r items names wh jp lim off aggExprs0 = do
  probes <- newPipelineProbes
  -- an outer-level aggregate (its arguments read enclosing columns and none of this query's own)
  -- is 42803 (grammar.md §26)
  when (isJust (qcOuter ctx)) $ forM_ aggExprs0 $ \a -> case a of
    Call f -> do
      let refs = concatMap columnRefs (fArgs f ++ maybe [] pure (fFilter f) ++ map oExpr (fOrder f))
          bs = relBindings rel
          local (q, n) = case q of
            Nothing -> any (\b -> bName b == n && not (bQualifiedOnly b)) bs
            Just qq -> any (\b -> bName b == n && not (null (bQualifier b)) && last (bQualifier b) == qq) bs
          real = [x | x@(q, _) <- refs, q /= Just "$subquery"]
      when (not (null real) && not (any local real) && length real == length refs) $
        throwIO (sqlError "42803" ("aggregate function calls cannot reference only outer-level columns: " ++ fName f))
    _ -> pure ()
  let aggList = aggExprs0
  -- one grouping term: an ordinal, an output alias, or an input expression (§15)
  let term g = case g of
        Lit LInteger t -> do
          n <- either throwIO pure (parseIntegerLiteral t)
          when (n < 1 || n > toInteger (length items)) $ throwIO (sqlError "42P10" ("GROUP BY position " ++ show n ++ " is not in select list"))
          pure (itemExpr (items !! (fromInteger n - 1)))
        ColName [nm] | nm `notElem` map bName (relBindings rel), Just i <- elemIndex nm names -> pure (itemExpr (items !! i))
        _ -> pure g
      -- a column group: a tuple, or one term
      colGroup g = case g of
        Call f | fName f == "$grouping_tuple" -> mapM term (fArgs f)
        _ -> pure <$> term g
      special g = case g of
        Call f -> fName f `elem` ["$rollup", "$cube", "$grouping_sets"]
        _ -> False
      -- the grouping sets one GROUP BY element expands to (aggregates.md §12)
      expand g = case g of
        Call f | fName f == "$rollup" -> do
          gs <- mapM colGroup (fArgs f)
          pure [concat (take k gs) | k <- [length gs, length gs - 1 .. 0]]
        Call f | fName f == "$cube" -> do
          gs <- mapM colGroup (fArgs f)
          let n = length gs
          pure [concat [gx | (j, gx) <- zip [0 ..] gs, testBitI mask (n - 1 - j)] | mask <- [2 ^ n - 1, 2 ^ n - 2 .. 0 :: Integer]]
        Call f | fName f == "$grouping_sets" -> concat <$> mapM expand (fArgs f)
        _ -> pure <$> colGroup g
      testBitI x b = (x `div` (2 ^ b)) `mod` 2 == 1
      multiSets = any special (selGroup sel)
  when (multiSets && length (filter special (selGroup sel)) > 12 && False) $ pure ()
  setsSyntax <-
    if multiSets
      then foldM (\acc g -> do
          es <- expand g
          let next = [a ++ b | a <- acc, b <- es]
          when (length next > 4096) $ throwIO (sqlError "54001" "statement is too complex: more than 4096 grouping sets")
          pure next) [[]] (selGroup sel)
      else (\gs -> [concat gs]) <$> mapM colGroup (selGroup sel)
  -- a single grouping set holding a base table's whole primary key also groups by that table's
  -- other columns, which it determines (§16)
  let leaves f = case f of
        FTable qn alias cols | Just t <- lookupTable (qcSnapshot ctx) (last qn) -> [(fromMaybe (last qn) alias, t, cols ++ drop (length cols) (map colName (tblColumns t)))]
        FJoin l r' _ _ _ _ -> leaves l ++ leaves r'
        FGrouped inner Nothing _ -> leaves inner
        _ -> []
      tableLeaves = concatMap leaves (selFrom sel)
      refersTo label nm e = case e of
        ColName [c] -> c == nm && length [() | (lb, _, ns) <- tableLeaves, nm `elem` ns, lb /= label || True] == 1
        ColName [q, c] -> q == label && c == nm
        _ -> False
      single0 = concat setsSyntax
      dependent =
        if multiSets
          then []
          else concat
            [ [ColName [label, n] | (i, n) <- zip [0 :: Int ..] ns, i `notElem` tblPrimaryKey t, not (any (refersTo label n) single0)]
            | (label, t, ns) <- tableLeaves
            , not (null (tblPrimaryKey t))
            , all (\pkc -> any (refersTo label (ns !! pkc)) single0) (tblPrimaryKey t)
            ]
  -- the master grouping columns: the ordered union of every set's terms
  let groupExprs = if multiSets then foldl (\acc e -> if e `elem` acc then acc else acc ++ [e]) [] (concat setsSyntax) else concat setsSyntax ++ dependent
      setMembers = if multiSets then [[i | (i, e) <- zip [0 ..] groupExprs, e `elem` st] | st <- setsSyntax] else [[0 .. length groupExprs - 1]]
  -- GROUPING(args): a synthetic trailing column per call (§12)
  let groupingCalls = foldl (\acc c -> if c `elem` acc then acc else acc ++ [c]) [] (concatMap collectGrouping (map itemExpr items ++ maybe [] pure (selHaving sel) ++ map oExpr (selOrder sel)))
      collectGrouping e = case e of
        Call f | fName f == "grouping" -> [e]
        Subquery _ -> []
        Exists _ -> []
        _ -> concatMap collectGrouping (children e)
  groupingArgs <- forM groupingCalls $ \c -> case c of
    Call f | fStar f || null (fArgs f) -> throwIO (syntaxError "syntax error at or near \")\"")
    Call f -> forM (fArgs f) $ \a -> do
      a' <- term a
      -- an outer column belongs to the outer query level (PostgreSQL rejects it)
      outerArg <- (do
          e <- unmetered (qcMeter ctx) (resolve r a' Nothing)
          pure (case exNode e of NOuter _ -> True; _ -> False)) `catch` \(_ :: SqlError) -> pure False
      when outerArg $ throwIO (sqlError "42803" "arguments to GROUPING must be grouping expressions of the associated query level")
      maybe (throwIO (sqlError "42803" "arguments to GROUPING must be grouping expressions of the associated query level")) pure (elemIndex a' groupExprs)
    _ -> pure []
  forM_ groupExprs $ \g -> unless (null (collectAggregates g)) $ throwIO (sqlError "42803" "aggregate functions are not allowed in GROUP BY")
  keyExprs <- forM groupExprs $ \g -> do
    e <- resolveFolded r g Nothing
    either throwIO pure (requireComparable (exType e))
    sortTarget e
    pure e
  forM_ aggList $ \case
    Call f | any (not . null . collectWindowCalls) (fArgs f ++ maybe [] pure (fFilter f)) ->
      throwIO (sqlError "42803" "aggregate function calls cannot contain window function calls")
    _ -> pure ()
  specs <- forM aggList $ \case
    Call f | (fWithinGroup f && fName f `elem` hypotheticalNames) || fName f `elem` osaNames -> do
      -- an ordered-set / hypothetical-set aggregate (aggregates.md §13, §17–§19): the WITHIN
      -- GROUP keys are the per-row operand, buffered and sorted; the direct arguments resolve in
      -- the grouped context, once per group
      let name = fName f
          hyp = name `elem` hypotheticalNames
      unless (fWithinGroup f) $ throwIO (undefinedFunction ("function " ++ name ++ "() does not exist"))
      unless (name `elem` osaNames || hyp) $ throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
      when (fDistinct f) $ throwIO (syntaxError ("cannot use DISTINCT with WITHIN GROUP"))
      when (not hyp && length (fOrder f) /= 1) $ throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
      when (hyp && length (fOrder f) /= length (fArgs f)) $ throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
      when (name == "mode" && not (null (fArgs f))) $ throwIO (undefinedFunction "function mode does not exist")
      when (name /= "mode" && not hyp && length (fArgs f) /= 1) $ throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
      forM_ (fArgs f ++ map oExpr (fOrder f)) $ \a -> unless (null (collectAggregatesWith (hostAggs ctx) a)) $ throwIO (sqlError "42803" "aggregate function calls cannot be nested")
      keys <- forM (fOrder f) $ \o -> do
        ke <- resolve r (oExpr o) Nothing >>= textIfUnknown r (oExpr o)
        sortTarget ke
        pure (ke, o)
      filt <- forM (fFilter f) $ \fe -> do
        e <- resolve r fe (Just tBool)
        when (exType e /= tBool) $ throwIO (typeMismatch "argument of FILTER must be type boolean")
        pure e
      let kt = exType (fst (head keys))
          numericT x = isInteger x || isFloat x || tKind x == KDecimal
      t <- case name of
        "mode" -> pure kt
        "percentile_disc" -> pure kt
        "percentile_cont"
          | numericT kt -> pure tF64
          | tKind kt == KInterval -> pure tInterval
          | otherwise -> throwIO (undefinedFunction ("function percentile_cont(double precision, " ++ typeName kt ++ ") does not exist"))
        _ | name `elem` ["rank", "dense_rank"] -> pure tI64
        _ -> pure tF64
      pure (AggSpec name Nothing False filt t Nothing keys)
    Call original -> do
      let f = if fWithinGroup original
                then original {fArgs = fArgs original ++ map oExpr (fOrder original), fOrder = [], fWithinGroup = False, fStar = False}
                else original
      forM_ (fArgs f) $ \a -> unless (null (collectAggregatesWith (hostAggs ctx) a)) $ throwIO (sqlError "42803" "aggregate function calls cannot be nested")
      (arg, extra) <-
        if fStar f
          then do
            unless (fName f == "count") $ throwIO (undefinedFunction ("function " ++ fName f ++ "(*) does not exist"))
            pure (Nothing, Nothing)
          else case fArgs f of
            [a] | fName f /= "string_agg" && not (isObjectAgg (fName f)) && fName f `notElem` statTwo -> do
              let untyped = isNullLit a || case unwrap a of Param _ -> True; _ -> False
              when (untyped && fName f `elem` (["sum", "avg", "array_agg"] ++ statOne ++ bitAggs)) $
                throwIO (sqlError "42725" ("function " ++ fName f ++ "(unknown) is not unique"))
              -- an unknown argument of a host aggregate's name takes its one slot type (§4.2.3)
              let hostSlots = [head (haArgs h) | h <- hrAggs (envHost (mEnv (qcMeter ctx))), haName h == fName f, length (haArgs h) == 1]
              e <- case hostSlots of
                [slot] | isBareString a && fName f `notElem` aggregateNames -> resolve r a (Just slot)
                _ -> resolve r a Nothing >>= textIfUnknown r a
              when (fName f `elem` ["json_agg", "json_agg_strict"] && fDistinct f && tKind (exType e) == KJson) $
                throwIO (undefinedFunction "could not identify an equality operator for type json")
              pure (Just e, Nothing)
            [a, d] | fName f == "string_agg" -> do
              -- a bpchar value is a text argument: stripped (bpchar.md §7)
              e <- (stripBpchar <$> resolve r a Nothing) >>= textIfUnknown r a
              de <- resolve r d (Just (exType e)) >>= textIfUnknown r d
              -- string_agg(text, text) or string_agg(bytea, bytea) (aggregates.md)
              let fam t = case tKind t of
                    KText -> Just KText
                    KUnknown -> Just KText
                    KBytea -> Just KBytea
                    _ -> Nothing
              when (fam (exType e) == Nothing || fam (exType e) /= fam (exType de)) $
                throwIO (undefinedFunction ("function string_agg(" ++ typeName (exType e) ++ ", " ++ typeName (exType de) ++ ") does not exist"))
              pure (Just e, Just de)
            [y, x] | fName f `elem` statTwo -> do
              let doubleArg a = do
                    e <- resolve r a (Just tF64)
                    if isNumeric (exType e) && tKind (exType e) /= KF64 then widenFloat r e else pure e
              ye <- doubleArg y
              xe <- doubleArg x
              let numericT t = isInteger t || isFloat t || tKind t == KDecimal
              unless (numericT (exType ye) && numericT (exType xe)) $ throwIO (undefinedFunction ("function " ++ fName f ++ "(" ++ typeName (exType ye) ++ ", " ++ typeName (exType xe) ++ ") does not exist"))
              pure (Just ye, Just xe)
            [k, v] | isObjectAgg (fName f) -> do
              ke <- resolve r k Nothing >>= textIfUnknown r k
              ve <- resolve r v Nothing >>= textIfUnknown r v
              pure (Just ke, Just ve)
            [] | fName f == "count" -> throwIO (sqlError "42809" "count must be called with *")
            _ -> throwIO (undefinedFunction ("function " ++ fName f ++ " does not exist"))
      filt <- forM (fFilter f) $ \fe -> do
        e <- resolve r fe (Just tBool)
        when (exType e /= tBool) $ throwIO (typeMismatch "argument of FILTER must be type boolean")
        pure e
      (specName, t) <- maybe (pure (fName f, tI64)) (\a -> resolveAggType (qcMeter ctx) (fName f) (exType a)) arg
      when (fWithinGroup original) $ throwIO (sqlError "42809" (fName f ++ " is not an ordered-set aggregate"))
      -- DISTINCT compares the argument values, so its type needs an equality operator
      when (fDistinct f) $ forM_ arg $ \a -> either throwIO pure (requireComparable (exType a))
      when (fDistinct f) $ forM_ (fOrder f) $ \o ->
        unless (oExpr o `elem` fArgs f) $ throwIO (sqlError "42P10" "in an aggregate with DISTINCT, ORDER BY expressions must appear in argument list")
      ords <- forM (fOrder f) $ \o -> do
        unless (null (collectAggregates (oExpr o))) $ throwIO (sqlError "42803" "aggregate function calls cannot be nested")
        unless (null (collectWindowCalls (oExpr o))) $ throwIO (sqlError "42803" "aggregate function calls cannot contain window function calls")
        ke <- case oExpr o of
          Lit LInteger _ -> pure (constExpr (vInt tI64 0))
          ex -> resolve r ex Nothing
        when (tKind (exType ke) == KJson) $ throwIO (undefinedFunction "could not identify an ordering operator for type json")
        pure (ke, o)
      -- min/max compare under the argument's collation: a conflicted one is 42P22 (collation.md §1)
      when (fName f `elem` ["min", "max"]) $ forM_ arg $ \a -> throwR (collRequire (exColl a))
      pure (AggSpec specName arg (fDistinct f) filt t extra ords)
    _ -> throwIO (sqlError "XX000" "internal: aggregate expected")
  -- an outer-column key read back under another spelling (`x` / `o.x`) is the same grouped key
  let outerSlot e = case exNode e of
        NOuter inner | NColumn j <- exNode inner -> Just j
        _ -> Nothing
      keyOuter = [(k, j) | (k, ke) <- zip [0 :: Int ..] keyExprs, Just j <- [outerSlot ke]]
      colNamesIn e = case e of
        ColName _ -> [e]
        Subquery _ -> []
        Exists _ -> []
        _ -> concatMap colNamesIn (children e)
  outerAliases <-
    if null keyOuter
      then pure []
      else fmap concat . forM (nub (concatMap colNamesIn (map itemExpr items ++ maybe [] pure (selHaving sel) ++ map oExpr (selOrder sel)))) $ \c ->
        if c `elem` groupExprs
          then pure []
          else (do
              e <- unmetered (qcMeter ctx) (resolve r c Nothing)
              pure [(c, ColName ["$group", "k" ++ show k]) | Just j <- [outerSlot e], (k, j') <- keyOuter, j' == j]) `catch` \(_ :: SqlError) -> pure []
  -- the synthetic group row: [key…, aggregate…]
  let nk = length keyExprs
      keyBindings =
        [ case g of
            ColName parts | Just b <- findBinding parts -> b
            _ -> (binding ["$group"] ("k" ++ show i) (exType ke)) {bQualifiedOnly = True, bColl = exColl ke}
        | (i, g, ke) <- zip3 [0 :: Int ..] groupExprs keyExprs
        ]
      findBinding parts = case [b | b <- rBindings r, bName b == last parts, length parts == 1 || bQualifier b == init parts || (not (null (bQualifier b)) && last (bQualifier b) == head parts)] ++ [b | b <- rBindings r, bScalarFunction b, bQualifier b == parts] of
        (b : _) -> Just b
        [] -> Nothing
      aggBindings = [(binding ["$agg"] ("a" ++ show i) (agType s)) {bQualifiedOnly = True} | (i, s) <- zip [0 :: Int ..] specs]
      -- a column-name key that binds a column (a whole-row name is an expression key)
      isColNameE (ColName parts) = isJust (findBinding parts)
      isColNameE _ = False
      groupingBindings = [(binding ["$grouping"] ("g" ++ show i) tI32) {bQualifiedOnly = True} | (i, _) <- zip [0 :: Int ..] groupingCalls]
      subTable =
        [(c, ColName ["$grouping", "g" ++ show i]) | (i, c) <- zip [0 :: Int ..] groupingCalls]
          ++ [(a, ColName ["$agg", "a" ++ show i]) | (i, a) <- zip [0 :: Int ..] aggList]
          ++ [(g, ColName ["$group", "k" ++ show i]) | (i, g) <- zip [0 :: Int ..] groupExprs, not (isColName g)]
          ++ outerAliases
      isColName = isColNameE
  gframe <- newFrame
  dr0 <- newResolver (qcArgs ctx) keyBindings gframe (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
  let dr = dr0 {rGrouped = rBindings r}
  -- the ordered-set direct arguments, over the group's key slots (§17)
  directs <- forM (zip aggList specs) $ \(a, sp) -> case a of
    Call f | agName sp `elem` osaNames ++ hypotheticalNames, fWithinGroup f -> do
      ds <- forM (zip [0 :: Int ..] (fArgs f)) $ \(i, d) -> do
        e <- resolve dr (substitute [(g, ColName ["$group", "k" ++ show j]) | (j, g) <- zip [0 :: Int ..] groupExprs, not (isColNameE g)] d) (if agName sp `elem` hypotheticalNames then Just (exType (fst (agOrder sp !! i))) else Nothing)
        let et = exType e
            numericT x = isInteger x || isFloat x || tKind x == KDecimal || tKind x == KUnknown
        when (agName sp `elem` ["percentile_cont", "percentile_disc"] && not (numericT et || (tKind et == KArray && maybe False numericT (tElement et)))) $
          throwIO (undefinedFunction ("function " ++ agName sp ++ "(" ++ typeName et ++ ") does not exist"))
        pure e
      pure ds
    _ -> pure []
  let isArrayFraction sp ds = agName sp `elem` ["percentile_cont", "percentile_disc"] && any (\d -> tKind (exType d) == KArray) ds
      specs' = [if isArrayFraction sp ds then sp {agType = tArray (agType sp)} else sp | (sp, ds) <- zip specs directs]
      -- min/max and mode/percentile_disc carry their value argument's collation (collation.md §1)
      aggColl sp
        | agName sp `elem` ["min", "max"] = maybe collNone (collAsColumn . exColl) (agArg sp)
        | agName sp `elem` ["mode", "percentile_disc"] = case agOrder sp of
            ((e, _) : _) -> collAsColumn (exColl e)
            [] -> collNone
        | otherwise = collNone
      aggBindings' = [(binding ["$agg"] ("a" ++ show i) (agType sp)) {bQualifiedOnly = True, bColl = aggColl sp} | (i, sp) <- zip [0 :: Int ..] specs']
  gr0 <- newResolver (qcArgs ctx) (keyBindings ++ aggBindings' ++ groupingBindings) gframe (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
  let gr = gr0 {rGrouped = rBindings r}
  -- window functions over the grouped rows (window.md §2, S8)
  let winCalls = concatMap (collectWindowCalls . itemExpr) items ++ concatMap (collectWindowCalls . oExpr) (selOrder sel)
      substWin w = case w of
        WindowCall f mspec nm -> WindowCall f {fArgs = map (substitute subTable) (fArgs f)} (fmap substSpec mspec) nm
        _ -> w
      substSpec sp = sp {wsPartition = map (substitute subTable) (wsPartition sp), wsOrder = [o {oExpr = substitute subTable (oExpr o)} | o <- wsOrder sp]}
      selW = sel {selWindows = [(n, substSpec sp) | (n, sp) <- selWindows sel]}
  (pr, pframe, winStage) <-
    if null winCalls
      then pure (gr, gframe, Nothing)
      else do
        specs <- mapM (resolveWindow selW gr . substWin) winCalls
        wframe <- newFrame
        let wb = [(binding ["$win"] ("w" ++ show wi) (wsType sp)) {bQualifiedOnly = True, bColl = winColl sp} | (wi, sp) <- zip [0 :: Int ..] specs]
            tbl = [(c, ColName ["$win", "w" ++ show wi]) | (wi, c) <- zip [0 :: Int ..] winCalls]
        wr0 <- newResolver (qcArgs ctx) (keyBindings ++ aggBindings' ++ groupingBindings ++ wb) wframe (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
        pure (wr0 {rGrouped = rBindings r}, wframe, Just (specs, tbl))
  let fullSub e = substitute (maybe [] snd winStage ++ subTable) e
  forM_ items $ \it -> case itemExpr it of
    Param i -> markFreeParam (qcMeter ctx) i
    _ -> pure ()
  projections <- forM items $ \it -> inParamClause pr 2 (resolveFolded pr (fullSub (itemExpr it)) Nothing)
  checkWindowClauseExprs sel (\e -> () <$ resolve gr (substitute subTable e) Nothing)
  -- a HAVING aggregate reads its own aggregate slot (the list orders items, then HAVING)
  let itemAggs = length (concatMap (collectAggregatesWith (hostAggs ctx) . itemExpr) items)
      havingOwn h = [(a, ColName ["$agg", "a" ++ show (itemAggs + j)]) | (j, a) <- zip [0 :: Int ..] (collectAggregatesWith (hostAggs ctx) h), itemAggs + j < length aggList]
  having <- forM (selHaving sel) $ \h -> inParamClause gr 3 $ do
    e <- resolveFoldedPredicate gr (substitute (havingOwn h ++ subTable) h)
    when (exType e /= tBool) $ throwIO (typeMismatch "argument of HAVING must be type boolean")
    pure e
  orderSyntax <- orderKeyExprs pr items names (selOrder sel)
  when (selDistinct sel && null (selDistinctOn sel)) $ forM_ orderSyntax $ \k ->
    unless (k `elem` map itemExpr items) $ throwIO (sqlError "42P10" "for SELECT DISTINCT, ORDER BY expressions must appear in select list")
  orderKeys0 <- forM orderSyntax $ \k -> do
    e <- resolveFolded pr (fullSub k) Nothing
    sortTarget e
    pure e
  donInfo <- distinctOnPlan pr fullSub items names sel orderSyntax orderKeys0
  let (orderKeys, aggDirs, dedupN) = case donInfo of
        Just (_, ks, ds, n) -> (ks, ds, n)
        Nothing -> (orderKeys0, selOrder sel, 0)
      donKeys = fmap (const (take dedupN orderKeys)) donInfo
  physInfo <- singlePhys ctx rel r wh lim off $ \tch -> Shape
    { shWhere = wh
    , shAgg = Just (AggShape keyExprs (concat [maybe [] pure (agArg sp) ++ maybe [] pure (agFilter sp) | sp <- specs]) (length specs) having (length setMembers))
    , shDistinct = selDistinct sel
    , shOrderCount = length aggDirs
    , shOrderExprs = [k | k <- orderKeys, not (bareColumn k)]
    , shLimit = literalInt lim
    , shOffset = literalInt off
    , shProj = projections
    , shTouched = tch
    , shWindow = fmap (\(sps, _) -> (concat [wsPart sp ++ map (\(e, _, _) -> e) (wsOrd sp) ++ wsArgs sp | sp <- sps], length sps)) winStage
    , shDistinctOn = donKeys
    }
  tchAll <- touched r
  let phys = fmap (\(sh, t, preds) -> choosePhys t preds sh Nothing) physInfo
      joinShape = Shape
        { shWhere = jp >>= pResidual
        , shAgg = Just (AggShape keyExprs (concat [maybe [] pure (agArg sp) ++ maybe [] pure (agFilter sp) | sp <- specs]) (length specs) having (length setMembers))
        , shDistinct = selDistinct sel
        , shOrderCount = length aggDirs
        , shOrderExprs = [k | k <- orderKeys, not (bareColumn k)]
        , shLimit = literalInt lim
        , shOffset = literalInt off
        , shProj = projections
        , shTouched = 0
        , shWindow = fmap (\(sps, _) -> (concat [wsPart sp ++ map (\(e, _, _) -> e) (wsOrd sp) ++ wsArgs sp | sp <- sps], length sps)) winStage
        , shDistinctOn = donKeys
        }
      joinChoice = fmap (\p -> pChoose p joinShape Nothing tchAll) jp
      explainNode = case joinChoice of
        Just jc -> Just (pipelineAbove (chNode jc) joinShape False Nothing (whereContradiction wh))
        Nothing -> case phys of
          Just ph -> Just (estimatePipeline ph (maybe undefined (\(sh, _, _) -> sh) physInfo))
          Nothing -> fmap (\n -> pipelineAbove n joinShape {shWhere = wh} False Nothing (whereContradiction wh)) (fmap (wrapSingle ctx (selFrom sel)) (relNode rel))
      aggSource m sink = staged (Just (prFrom probes)) aggSource0 m sink
      aggSource0 m sink = case (joinChoice, phys, relTable rel) of
        (Just jc, _, _) -> chRun jc m sink
        (_, Just ph, Just (t, _)) -> physSource ph False (tableRowValues t) m sink
        _ -> relRun rel m sink
  let types = map exType projections
      colls = map exColl projections
      grouped = selHasGroup sel
      contradiction = whereContradiction wh
      -- query memory (memory.md §5.4): which lane a grouped statement takes decides what it holds.
      -- The columnar aggregate lane: one base table under a full or PK bound, one grouping set that
      -- is whole-table or a single integer key, and count/sum/avg/min/max over a column or an
      -- allowlisted expression; anything else takes the eager row path.
      maskRow vals = [IS.member i tchAll | i <- [0 .. length vals - 1]]
      laneBound = case phys of
        Just ph -> case cBound (phCand ph) of
          BFull -> not (cSibling (phCand ph))
          BPk {} -> True
          _ -> False
        Nothing -> True
      laneSpecOk sp = not (agDistinct sp) && isNothing (agFilter sp) && null (agOrder sp) && isNothing (agExtra sp) && case (agName sp, agArg sp) of
        ("count", Nothing) -> True
        (n, Just a)
          | n `elem` ["count", "min", "max"] -> bareColumn a || discardSafe a
          | n `elem` ["sum", "avg"] -> (isInteger (exType a) || isFloat (exType a) || tKind (exType a) == KDecimal) && (bareColumn a || discardSafe a)
        _ -> False
      laneKeyOk = case keyExprs of
        [] -> True
        -- an integer layout class: the integers and the temporal types (layout-classes.md §3)
        [k] -> (isInteger (exType k) || tKind (exType k) `elem` [KDate, KTime, KTimestamp, KTimestamptz]) && (bareColumn k || discardSafe k)
        _ -> False
      laneShape = isNothing joinChoice && isJust (relTable rel) && laneBound && length setMembers == 1 && null groupingArgs && laneKeyOk
        && not (selDistinct sel) && null (selDistinctOn sel) && isNothing winStage && not (null specs) && all laneSpecOk specs && not contradiction
      -- a lane run that evaluates an expression per survivor is always an attempt (cost.md §6.1)
      laneExprOps = any (maybe False (not . bareColumn) . agArg) specs || any (not . bareColumn) keyExprs
      laneSafe = maybe True discardSafe wh && maybe True discardSafe having && all discardSafe orderKeys
      appended ks = sum [valueBytes k | (k, e) <- zip ks orderKeys, not (bareColumn e)]
      heldBytes (ks, gv, _) = rowBytes gv + appended ks
      run m out = do
        limitN <- evalBound m lim maxBound "2201W"
        skipN <- evalBound m off 0 "2201X"
        prof <- profiling m
        ceilingArmed <- hasCeiling m
        let lane = memActive m && laneShape && not prof
        sorted <-
          if lane && not laneExprOps && not ceilingArmed
            then blocking m True
            else
              if lane && laneSafe
                then do
                  passes <- (True <$ guard m) `catch` sqlFalse
                  if not passes
                    then blocking m False
                    else do
                      mk <- meterMark m
                      ranBefore <- length <$> readIORef (qcRan ctx)
                      r <- (Right <$> (blocking m True <* guard m)) `catch` (pure . Left)
                      case r of
                        Right x -> pure x
                        Left e
                          | errCode e == "57014" -> throwIO e
                          | otherwise -> do
                              meterRewind m mk
                              -- a discarded attempt forgets the subqueries it ran (cost.md §6.1)
                              ran <- readIORef (qcRan ctx)
                              let n = length ran - ranBefore
                              sequence_ (take n ran)
                              writeIORef (qcRan ctx) (drop n ran)
                              blocking m False
                else blocking m False
        let window = take (fromIntegral (min limitN (fromIntegral (length sorted)))) (drop (fromIntegral skipN) sorted)
            go [] = pure ()
            go ((_, gv, _) : rest) = do
              setFrame pframe gv
              chargeN m costRowProduced
              vals <- mapM (\p -> exRun p m) projections
              c <- out vals
              when c (go rest)
        if selDistinct sel
          then do
            -- DISTINCT over grouped rows: each first occurrence adds a dedup entry and its row
            seen <- newIORef []
            outRows <- newIORef []
            seenHeld <- newIORef 0
            forM_ sorted $ \(_, gv, _) -> atStage m (Just (prDistinct probes)) $ do
              setFrame pframe gv
              vals <- mapM (\p -> exRun p m) projections
              mapM_ (\v -> chargeN m (payload v * costHashKey)) vals
              sn <- readIORef seen
              unless (any (rowEq vals) sn) $ do
                when (memActive m) $ do
                  admitBytes m "distinct entry" (entryBytes vals)
                  modifyIORef' seenHeld (+ entryBytes vals)
                  admitBytes m "distinct row" (rowBytes vals)
                writeIORef seen (vals : sn) >> modifyIORef' outRows (vals :)
            readIORef seenHeld >>= releaseBytes m "distinct entries"
            releaseBytes m "group rows" (sum (map heldBytes sorted))
            rows <- reverse <$> readIORef outRows
            let start = fromIntegral (min (fromIntegral skipN) (fromIntegral (length rows) :: Integer))
                w = take (fromIntegral (min limitN (fromIntegral (length rows)))) (drop start rows)
            -- the rows outside the window are discarded; each kept row leaves as it is yielded
            releaseRows m "distinct outside window" (take start rows ++ drop (start + length w) rows)
            let emit [] = pure ()
                emit (v : rest) = do
                  chargeN m costRowProduced
                  releaseRows m "distinct row yielded" [v]
                  c <- out v
                  when c (emit rest)
            emit w
          else do
            go window
            -- the projecting drive consumed the group rows (memory.md §5.3)
            releaseBytes m "group rows" (sum (map heldBytes sorted))
      blocking m laneMode = do
        let mem = memActive m
            eager = mem && not laneMode
            isBase = isNothing joinChoice && isJust (relTable rel)
            isJoin = isJust joinChoice
        setRefs <- forM setMembers $ \_ -> newIORef emptyGroups
        -- the row path materializes its relation, then filters every row before it folds any
        -- (cost.md §6.1): a key or operand error never precedes a later row's filter error
        allRef <- newIORef []
        unless contradiction $
          aggSource m $ \vals -> do
            when (eager && not isJoin) $ admitBytes m "relation row" (if isBase then rowBytesMasked (maskRow vals) vals else rowBytes vals)
            modifyIORef' allRef (vals :)
            pure True
        allRows <- reverse <$> readIORef allRef
        when eager $
          if isJoin
            then admitBytes m "join output" (sum [rowBytesMasked (maskRow v) v | v <- allRows])
            else unless isBase $ releaseBytes m "relation re-measure" (sum [rowBytes v - rowBytesMasked (maskRow v) v | v <- allRows])
        survRef <- newIORef []
        forM_ allRows $ \vals -> do
          setFrame frame vals
          ok <- case maybe wh pResidual jp of
            Nothing -> pure True
            Just e -> atStage m (Just (prFilter probes)) $ do
              v <- exRun e m
              pure (not (isNull v) && boolOf v)
          if ok
            then modifyIORef' survRef (vals :)
            else when eager $ releaseBytes m "where reject" (rowBytesMasked (maskRow vals) vals)
        survivors0 <- reverse <$> readIORef survRef
        -- the grouping keys, once per survivor; an expression key's value is appended to its row
        keyed <- forM survivors0 $ \vals -> do
          setFrame frame vals
          ks <- atStage m (Just (prAggregate probes)) $ mapM (\k -> exRun k m) keyExprs
          when eager $ forM_ (zip keyExprs ks) $ \(k, v) -> unless (bareColumn k) $ admitBytes m "group key value" (valueBytes v)
          pure (vals, ks)
        let keyHeld = sum [valueBytes v | (_, ks) <- keyed, (k, v) <- zip keyExprs ks, not (bareColumn k)]
        laneEntries <- newIORef 0
        groupRowsRef <- newIORef []
        forM_ (zip setMembers setRefs) $ \(members, groupsRef) -> do
          -- each group's operator state: its entry plus what its accumulators retain (§6.2/§6.3)
          chargesRef <- newIORef (IM.empty :: IM.IntMap Int64)
          let emptySet = null members
              addCharge gi b = modifyIORef' chargesRef (IM.insertWith (+) gi b)
          when (mem && emptySet) $ do
            admitBytes m "group entry" (entryBytes [])
            if laneMode then modifyIORef' laneEntries (+ entryBytes []) else addCharge 0 (entryBytes [])
          forM_ keyed $ \(vals, ksAll) -> do
            setFrame frame vals
            atStage m (Just (prAggregate probes)) $ do
              let ks = [if i `elem` members then v else nullOf (vType v) | (i, v) <- zip [0 ..] ksAll]
              mapM_ (\(i, v) -> let p = payload v in when (p > 0 && i `elem` members) (chargeN m (p * costHashKey))) (zip [0 :: Int ..] ksAll)
              gt <- readIORef groupsRef
              let found = groupLookup gt ks
                  gi = fromMaybe (IM.size (gtRows gt)) found
                  retain b = when (eager && b > 0) $ admitBytes m "retained input" b >> addCharge gi b
              when (mem && isNothing found && not emptySet) $ do
                let b = entryBytes (map (ksAll !!) members)
                admitBytes m "group entry" b
                if laneMode then modifyIORef' laneEntries (+ b) else addCharge gi b
              states0 <- case found of
                Just i | Just (_, st) <- IM.lookup i (gtRows gt) -> pure st
                _ -> pure (replicate (length specs) emptyAgg)
              states1 <- forM (zip specs states0) $ \(spec, st) -> do
                pass <- case agFilter spec of
                  Nothing -> pure True
                  Just f -> do
                    v <- exRun f m
                    pure (not (isNull v) && boolOf v)
                if not pass
                  then pure st
                  else do
                    v <- maybe (pure (vInt tI64 1)) (\a -> exRun a m) (agArg spec)
                    extra <- mapM (\d -> exRun d m) (agExtra spec)
                    -- a multi-argument aggregate's arguments travel as one row (aggregates.md §23)
                    when (isJust (agExtra spec)) $ operation m
                    if agDistinct spec
                      then do
                        let p = payload v
                        when (p > 0) (chargeN m (p * costHashKey))
                        chargeN m costAggregateAccumulate
                        -- every passing input evaluates and charges its ORDER BY keys, before the
                        -- DISTINCT check (cost.md §3 "sort_key / hash_key")
                        ks' <- forM (agOrder spec) $ \(ke, _) -> do
                          kv <- exRun ke m
                          chargeSortKey m ke kv
                          pure kv
                        let keepsNull = agName spec == "array_agg" || agName spec `elem` jsonAggregates
                            dup = any (\w -> (isNull v && isNull w) || (not (isNull v) && not (isNull w) && valuesEqual v w)) (asList' st)
                            asList' = map (\(_, x, _) -> x) . asBuf
                        if dup || (isNull v && not keepsNull)
                          then pure st
                          else
                            if null (agOrder spec)
                              then do
                                let seenDup = any (\w -> (isNull v && isNull w) || (not (isNull v) && not (isNull w) && valuesEqual v w)) (asDistinct st)
                                if seenDup
                                  then pure st
                                  else do
                                    retain (entryBytes [v])
                                    st' <- accumulate m spec st v extra
                                    retain (retainedBytes spec v extra)
                                    pure st' {asDistinct = v : asDistinct st}
                              else do
                                retain (entryBytes [v])
                                ksM <- retainedKeys m spec ks'
                                retain (rowBytes (ksM ++ [v]))
                                pure st {asBuf = asBuf st ++ [(ks', v, extra)]}
                      else do
                        chargeN m costAggregateAccumulate
                        if null (agOrder spec)
                          then do
                            st' <- accumulate m spec st v extra
                            retain (retainedBytes spec v extra)
                            pure st'
                          else do
                            ks' <- forM (agOrder spec) $ \(ke, _) -> do
                              kv <- exRun ke m
                              chargeSortKey m ke kv
                              pure kv
                            ksM <- retainedKeys m spec ks'
                            retain $ case () of
                              _ | agName spec `elem` osaNames -> case ks' of
                                    (k : _) | not (isNull k) -> valueBytes k
                                    _ -> 0
                                | agName spec `elem` hypotheticalNames -> rowBytes ksM
                                | otherwise -> rowBytes (ksM ++ [v])
                            pure st {asBuf = asBuf st ++ [(ks', v, extra)]}
              writeIORef groupsRef (groupStore gt found ks states1)
          gs0 <- IM.toList . gtRows <$> readIORef groupsRef
          let gs = if emptySet && null gs0 then [(0, (map (nullOf . exType) keyExprs, replicate (length specs) emptyAgg))] else gs0
              gvals = [vInt tI32 (fromIntegral (sum [2 ^ (length args - 1 - j) | (j, a) <- zip [0 :: Int ..] args, a `notElem` members] :: Integer)) | args <- groupingArgs]
          rows <- atStage m (Just (prAggregate probes)) $ forM gs $ \(gi, (ks, sts)) -> do
            setFrame gframe ks
            avs <- forM (zip3 specs' sts directs) $ \(sp, st, ds) ->
              if agName sp `elem` osaNames ++ hypotheticalNames && not (null (agOrder sp))
                then do
                  dvs <- unmetered m (mapM (\d -> exRun d m) ds)
                  -- a collated WITHIN GROUP finalize sort decorates each retained input (§6.8)
                  dec <- if not (eager && agName sp `elem` ["mode", "percentile_disc"]) then pure 0 else do
                    colls <- mapM (keyCollation m . fst) (agOrder sp)
                    fmap sum . forM (asBuf st) $ \(ks', _, _) -> do
                      b <- decorationBytes colls (take 1 ks')
                      admitBytes m "ordered-set decoration" b
                      pure b
                  r <- finalizeOrderedSet m sp st dvs
                  releaseBytes m "ordered-set decorations" dec
                  pure r
                else do
                  -- an in-aggregate ORDER BY folds its buffer in key order: the plan's own retention
                  when (eager && not (null (agOrder sp))) $ do
                    let b = sum [retainedBytes sp v x | (_, v, x) <- asBuf st]
                    when (b > 0) $ admitBytes m "ordered fold retained" b >> modifyIORef' chargesRef (IM.insertWith (+) gi b)
                  finalizeAggM m sp st
            let gv = ks ++ avs ++ gvals
            -- the finalized group's operator state gives way to its row (memory.md §6.2)
            when eager $ do
              c <- IM.findWithDefault 0 gi <$> readIORef chargesRef
              releaseBytes m "group state" c
              admitBytes m "group row" (rowBytes gv)
            pure gv
          modifyIORef' groupRowsRef (++ rows)
        groupRows <- readIORef groupRowsRef
        -- a vectorized table finalizes every group before admitting any group row
        when (mem && laneMode) $ do
          readIORef laneEntries >>= releaseBytes m "lane group entries"
          forM_ groupRows $ \gv -> admitBytes m "group row" (rowBytes gv)
        -- aggregation consumed the post-WHERE rows (memory.md §5.3)
        when eager $ releaseBytes m "post-WHERE rows" (sum [rowBytesMasked (maskRow v) v | v <- survivors0] + keyHeld)
        survivors <- atStage m (Just (prAggregate probes)) $ fmap catMaybes . forM groupRows $ \gv -> do
          setFrame gframe gv
          ok <- case having of
            Nothing -> pure True
            Just h -> do
              v <- exRun h m
              pure (not (isNull v) && boolOf v)
          unless ok $ releaseBytes m "having reject" (rowBytes gv)
          pure (if ok then Just gv else Nothing)
        windowed <- case winStage of
          Nothing -> pure survivors
          Just (wspecs, _) -> atStage m (Just (prWindow probes)) (computeWindows m gframe wspecs survivors)
        kept <- atStage m (Just (prSort probes)) $ forM windowed $ \gv -> do
          setFrame pframe gv
          ks <- mapM (\k -> exRun k m) orderKeys
          mapM_ (\(k, e) -> chargeSortKey m e k) (zip ks orderKeys)
          -- each ORDER BY expression value is appended to its group row (memory.md §5.1)
          admitBytes m "order value" (appended ks)
          pure (ks, gv, ())
        sorted0 <- if null orderKeys then pure kept else atStage m (Just (prSort probes)) (sortRowsMem m orderKeys aggDirs kept)
        if isJust donInfo
          then do
            let sorted1 = dedupOn dedupN sorted0
            releaseBytes m "distinct on drop" (sum (map heldBytes sorted0) - sum (map heldBytes sorted1))
            pure sorted1
          else pure sorted0
  let _ = nk
  ranOnce <- newIORef False
  pure (Plan names types colls (firstRun ranOnce (staged (Just (prTop probes)) run)) (fmap (attachProbes probes) explainNode) False)

-- VALUES and set operations ------------------------------------------------------------------------

-- | A VALUES relation: each row's expressions, typed by set-operation unification.
planValuesRel :: QCtx -> [[Expr]] -> IO ([SqlType], [Coll], Int64, Meter -> ([Value] -> IO Bool) -> IO ())
planValuesRel ctx rows = do
  let width = length (head rows)
  forM_ rows $ \row -> when (length row /= width) $ throwIO (syntaxError "VALUES lists must all be the same length")
  frame <- newFrame
  r <- newResolver (qcArgs ctx) [] frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
  exprs0 <- forM rows $ \row -> forM row $ \e -> case e of
    Default -> throwIO (syntaxError "DEFAULT is not allowed in this context")
    _ -> resolve r e Nothing
  -- A bare parameter's supplied value is not evidence for the column type.
  -- Infer from the other rows before binding it. Host registrations do not
  -- provide this hint (builtin-registration.md §3.6 item 5).
  types0 <- forM [0 .. width - 1] $ \c -> do
    let cells = [(row !! c, exType (es !! c)) | (row, es) <- zip rows exprs0]
        others = [t | (syn, t) <- cells, not (isBareString syn || isParamSyntax syn)]
        hasLit = any (isBareString . fst) cells
    case foldl (\acc t -> acc >>= \x -> common x t) (Right tUnknown) others of
      Right h | tKind h /= KUnknown
              , not (isHost h && any (isParamSyntax . fst) cells)
              , not hasLit || literalAdapts h -> pure h
      _ -> either throwIO pure (foldl (\acc row -> acc >>= \t -> common t (exType (row !! c))) (Right tUnknown) exprs0)
  -- a column keeps the typmod every row has, else none (create-table-as.md §2)
  let modOf t = (tPrecision t, tScale t, tMaxLength t)
      agreed c t = all (\row -> modOf (exType (row !! c)) == modOf t) exprs0
      stripMod t = t {tPrecision = -1, tScale = -1, tMaxLength = -1}
      types = [if tKind t == KUnknown then tText else if agreed c t then t else stripMod t | (c, t) <- zip [0 ..] types0]
  exprs <- forM (zip rows exprs0) $ \(row, es) -> forM (zip3 [0 ..] row es) $ \(c, syn, e) ->
    if isNullLit syn || (isParamSyntax syn && not (isHost (types !! c))) || (isAdaptable syn && exType e /= types !! c)
      then resolve r syn (Just (types !! c))
      else pure e
  -- a VALUES relation materializes every row (each row's expressions and row_produced), then
  -- delivers them until the consumer stops: a LIMIT above does not shorten it
  let run m sink = do
        built <- forM exprs $ \es -> do
          vals <- forM (zip [0 ..] es) $ \(c, e) -> exRun e m >>= \v -> castUnify m v (types !! c)
          chargeN m costRowProduced
          pure vals
        let go [] = pure ()
            go (vals : rest) = do
              ok <- sink vals
              when ok (go rest)
        go built
  -- a column takes its rows' common collation, like UNION ALL: disagreeing implicit ones leave it
  -- with none (collation.md §1)
  colls <- forM [0 .. width - 1] $ \c -> do
    let merged = foldl (\acc row -> acc >>= \a -> collMerge a (exColl (row !! c))) (Right collNone) exprs0
    case merged of
      Right m -> pure (if cConflict m then collAsColumn m else m)
      Left e -> throwIO e
  pure (types, colls, sum (map opNodes (concat exprs)), run)

planValuesQuery :: QCtx -> [[Expr]] -> [Order] -> Maybe Expr -> Maybe Expr -> IO Plan
planValuesQuery ctx rows ords lim off = do
  (types, colls, ops, run) <- planValuesRel ctx rows
  let names = ["column" ++ show i | i <- [1 .. length types]]
      sel = Select [Item (Star []) Nothing] Nothing ords lim off False [] [] Nothing [] [] False
      k = fromIntegral (length rows)
      vEst = Est k k noUnits {uProduced = k, uOps = ops}
      vNode = ENode "Subquery *VALUES*" "-" vEst [leafNode "Values" ("rows=" ++ show k) vEst]
      rel = Rel [(binding ["*VALUES*"] n t) {bColl = c} | (n, t, c) <- zip3 names types colls] run Nothing ["*VALUES*"] (Just vNode) IS.empty
  frame <- newFrame
  r <- newResolver (qcArgs ctx) (relBindings rel) frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
  mapM_ (markTouched r) (IS.toList (relTouched rel))
  items <- expandItems (relBindings rel) (selItems sel)
  constR <- newResolver (qcArgs ctx) [] frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
  l <- constBound constR lim
  o <- constBound constR off
  let _ = colls
  planPlain ctx sel rel frame r items names Nothing Nothing l o

-- | Wrap a plan in ORDER BY / LIMIT / OFFSET over its output columns.
wrapOrderLimit :: QCtx -> Plan -> [Order] -> Maybe Expr -> Maybe Expr -> IO Plan
wrapOrderLimit ctx p ords lim off
  | null ords && isNothing lim && isNothing off = pure p
  | otherwise = do
      frame <- newFrame
      let bs = [(binding [] n t) {bColl = collAsColumn c} | (n, t, c) <- zip3 (plNames p) (plTypes p) (plColls p)]
          exColl' i = if i < length (plColls p) then collAsColumn (plColls p !! i) else collNone
      r <- newResolver (qcArgs ctx) bs frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
      keys <- forM ords $ \o -> case oExpr o of
        Lit LInteger t -> do
          n <- either throwIO pure (parseIntegerLiteral t)
          when (n < 1 || n > toInteger (length (plNames p))) $ throwIO (sqlError "42P10" ("ORDER BY position " ++ show n ++ " is not in select list"))
          pure ((mkExpr (plTypes p !! (fromInteger n - 1)) (\_ -> readSlot frame (fromInteger n - 1))) {exColl = exColl' (fromInteger n - 1)})
        ColName [_] -> resolve r (oExpr o) Nothing
        -- an output column under COLLATE (PostgreSQL admits it: the collation is part of the key)
        Collate (ColName [_]) _ -> resolve r (oExpr o) Nothing
        ColName qs -> throwIO (undefinedTable ("missing FROM-clause entry for table \"" ++ last (init qs) ++ "\""))
        _ -> throwIO (featureNotSupported "invalid UNION/INTERSECT/EXCEPT ORDER BY clause")
      mapM_ sortTarget keys
      constR <- newResolver (qcArgs ctx) [] frame (qcOuter ctx) (queryHooks ctx) (Just (qcMeter ctx))
      l <- constBound constR lim
      o <- constBound constR off
      -- EXPLAIN: a trailing ORDER BY / LIMIT sits above the set operation, unmetered (estimator.md §8.3)
      let sortN n = if null ords then n else ENode "Sort" ("keys=" ++ show (length ords)) (enEst n) [n]
          limitN n = case (literalInt l, literalInt o) of
            (Nothing, Nothing) | isNothing l && isNothing o -> n
            (li, oi) ->
              let e = enEst n
                  rows = windowRows (eRows e) li oi
                  detail = unwords (["limit=" ++ show x | Just x <- [li]] ++ ["offset=" ++ show x | Just x <- [oi]])
               in ENode "Limit" (if null detail then "-" else detail) (Est rows rows (eUnits e)) [n]
      pure
        p
          { plExplain = fmap (limitN . sortN) (plExplain p)
          , plRun = \m out -> do
              limitN <- evalBound m l maxBound "2201W"
              skipN <- evalBound m o 0 "2201X"
              rows <- collectPlan p m
              keyed <- forM rows $ \row -> do
                setFrame frame row
                ks <- mapM (\k -> exRun k m) keys
                mapM_ (\(k, e) -> chargeSortKey m e k) (zip ks keys)
                pure (ks, row, ())
              sorted <- if null keys then pure keyed else sortRowsMem m keys ords keyed
              let start = fromIntegral (min (fromIntegral skipN) (fromIntegral (length sorted) :: Integer))
                  window = take (fromIntegral (min limitN (fromIntegral (length sorted)))) (drop start sorted)
                  go [] = pure ()
                  go ((_, row, _) : rest) = do
                    -- a buffered result row leaves as it is yielded (memory.md §5.3)
                    releaseRows m "set-op row yielded" [row]
                    c <- out row
                    when c (go rest)
              releaseRows m "set-op outside window" [r | (_, r, _) <- take start sorted ++ drop (start + length window) sorted]
              go window
          }

-- | Whether column i of a set-operation tree is an untyped NULL in every arm.
allNullCol :: Int -> Statement -> Bool
allNullCol i st = case st of
  SSetOp l r _ _ -> allNullCol i l && allNullCol i r
  SSelect sel | null (selFrom sel) || True -> case drop i (selItems sel) of
    (it : _) -> isNullLit (itemExpr it)
    [] -> False
  SValues rows _ _ _ -> not (null rows) && all (\row -> case drop i row of { (e : _) -> isNullLit e; [] -> False }) rows
  _ -> False

-- | A set-operation column that is a bare string literal in every row of that arm (types.md §5).
bareStrCol :: Int -> Statement -> Bool
bareStrCol i st = case st of
  SSelect sel -> case drop i (selItems sel) of
    (it : _) -> isBareString (itemExpr it)
    [] -> False
  SValues rows _ _ _ -> not (null rows) && all (\row -> case drop i row of { (e : _) -> isBareString e || isNullLit e; [] -> False }) rows && any (\row -> case drop i row of { (e : _) -> isBareString e; [] -> False }) rows
  _ -> False

-- | The bare string literals of an arm's column.
bareStrTexts :: Int -> Statement -> [String]
bareStrTexts i st = case st of
  SSelect sel -> [txt | (it : _) <- [drop i (selItems sel)], Lit LString txt <- [unwrap (itemExpr it)]]
  SValues rows _ _ _ -> [txt | row <- rows, (e : _) <- [drop i row], Lit LString txt <- [unwrap e]]
  _ -> []

planSetOp :: QCtx -> Statement -> [Order] -> Maybe Expr -> Maybe Expr -> IO Plan
planSetOp ctx stmt ords lim off = do
  p <- setOp stmt
  wrapOrderLimit ctx p ords lim off
  where
    setOp s = case s of
      SSetOp l r kind al -> do
        lp <- setOp l
        rp <- setOp r
        when (length (plTypes lp) /= length (plTypes rp)) $ throwIO (syntaxError ("each " ++ map toUpperC kind ++ " query must have the same number of columns"))
        -- an all-untyped-NULL column stays unknown (conformance.md §1); unknown literals resolve to text
        types <- forM (zip3 [0 :: Int ..] (plTypes lp) (plTypes rp)) $ \(i, a, b) -> do
          t <- case (bareStrCol i l, bareStrCol i r) of
            (True, False) | literalAdapts b -> adoptLits i l b
            (False, True) | literalAdapts a -> adoptLits i r a
            _ -> either throwIO pure (common a b)
          pure (if tKind t == KUnknown && not (allNullCol i s) then tText else t)
        -- an explicit COLLATE in an arm wins over an implicit one; two different implicit ones
        -- conflict, an error at once for every form that compares rows (collation.md §1)
        colls <- forM (zip3 (plColls lp) (plColls rp) types) $ \(a, b, t) -> do
          c <- either throwIO pure (collMerge a b)
          when (cConflict c && collatable t && not (kind == "union" && al)) $
            throwIO (sqlError "42P21" "collation mismatch between implicit collations")
          pure (if cConflict c then collAsColumn c else c)
        -- every form but UNION ALL compares rows, so each column needs an equality operator
        unless (kind == "union" && al) $ forM_ types (either throwIO pure . requireComparable)
        let run m out = do
              ls <- collectPlan lp m >>= mapM (convert m types)
              rs <- collectPlan rp m >>= mapM (convert m types)
              unless (kind == "union" && al) $ mapM_ (\row -> mapM_ (\v -> let pl = payload v in when (pl > 0) (chargeN m (pl * costHashKey))) row) (ls ++ rs)
              let result = combine kind al ls rs
              -- the combine's dedup entries (memory.md §6.2): an INTERSECT / EXCEPT first builds the
              -- right arm's set (one entry per distinct row), then a distinct form one per kept row;
              -- the arms and the entries are released when the combine completes
              when (memActive m) $ do
                let distinctRows = foldl (\acc x -> if any (rowEq x) acc then acc else acc ++ [x]) []
                    rightSet = if kind `elem` ["intersect", "except"] then sum (map entryBytes (distinctRows rs)) else 0
                    keptSet = if al then 0 else sum (map entryBytes result)
                admitBytes m "setop right set" rightSet
                admitBytes m "setop kept entries" keptSet
                releaseBytes m "setop entries" (rightSet + keptSet)
                releaseRows m "setop arms" (ls ++ rs)
              let go [] = pure ()
                  go (x : xs) = do
                    c <- out x
                    when c (go xs)
              go result
        -- estimator.md §7/§8.3: UNION ALL sums; DISTINCT forms cap by the group-count rule;
        -- INTERSECT is at most the smaller side and EXCEPT the left, at opaque selectivity
        let node = do
              ln <- plExplain lp
              rn <- plExplain rp
              let le = enEst ln
                  re' = enEst rn
                  sumRows = satAddE (eRows le) (eRows re')
                  k = length types
                  distinctCap x = min x (satPowE defaultDistinctValues k)
                  rows = case kind of
                    "union" -> if al then sumRows else distinctCap sumRows
                    "intersect" -> (if al then id else distinctCap) (estSel (SFrac (1, 3)) (min (eRows le) (eRows re')))
                    _ -> (if al then id else distinctCap) (estSel (SFrac (1, 3)) (eRows le))
                  label = toUpperC (head kind) : tail kind
              pure (ENode label (if al then "all" else "distinct") (Est rows rows (addUnits (eUnits le) (eUnits re'))) [ln, rn])
        pure (Plan (plNames lp) types colls run node False)
      _ -> planStatement ctx s
    -- an adopted bare literal converts with the statement's clock ('today', types.md §5)
    convert m types row = zipWithM (\t v -> if tKind (vType v) == KText && tKind t /= KText then castValue (Just m) v t else castUnify m v t) types row
    -- a bare literal arm converts at plan time, in the adopted type (types.md §5)
    adoptLits i arm t = do
      forM_ (bareStrTexts i arm) $ \txt -> literalValue (Just (qcMeter ctx)) txt t
      pure t
    toUpperC c = if c >= 'a' && c <= 'z' then toEnum (fromEnum c - 32) else c

-- | Multiset set operations over NULL-safe value-canonical row identity (grammar.md §25).
combine :: String -> Bool -> [[Value]] -> [[Value]] -> [[Value]]
combine kind al ls rs = case (kind, al) of
  ("union", True) -> ls ++ rs
  ("union", False) -> dedup (ls ++ rs)
  ("intersect", False) -> [x | x <- dedup ls, any (rowEq x) rs]
  ("intersect", True) -> multiIntersect ls rs
  ("except", False) -> [x | x <- dedup ls, not (any (rowEq x) rs)]
  ("except", True) -> multiExcept ls rs
  _ -> ls
  where
    dedup = foldl (\acc x -> if any (rowEq x) acc then acc else acc ++ [x]) []
    multiIntersect [] _ = []
    multiIntersect (x : xs) ys = case break (rowEq x) ys of
      (a, _ : b) -> x : multiIntersect xs (a ++ b)
      _ -> multiIntersect xs ys
    multiExcept [] _ = []
    multiExcept (x : xs) ys = case break (rowEq x) ys of
      (a, _ : b) -> multiExcept xs (a ++ b)
      _ -> x : multiExcept xs ys

-- Window functions (window.md) --------------------------------------------------------------------

-- | One resolved window function: its kind, arguments, partition/order keys and frame.
-- | A window result's collation: the value-returning functions carry their argument's (collation.md §1).
winColl :: WinSpec -> Coll
winColl sp
  | wsName sp `elem` ["lag", "lead", "first_value", "last_value", "nth_value", "min", "max"] = case wsArgs sp of
      (a : _) -> collAsColumn (exColl a)
      [] -> collNone
  | otherwise = collNone

data WinSpec = WinSpec
  { wsName :: String
  , wsArgs :: [Expression]
  , wsPart :: [Expression]
  , wsOrd :: [(Expression, Bool, Bool)] -- ^ key, descending, nulls first
  , wnFrame :: Maybe (String, (String, Maybe Int64, Maybe Value), (String, Maybe Int64, Maybe Value), String)
  , wsAgg :: Maybe AggSpec
  , wsType :: SqlType
  }

decIsNegativeV :: Value -> Bool
decIsNegativeV v = case vDatum v of
  DDec d -> decIsNegative d
  DFloat x -> x < 0
  _ -> False

windowFunctions :: [String]
windowFunctions = ["row_number", "rank", "dense_rank", "percent_rank", "cume_dist", "ntile", "lag", "lead", "first_value", "last_value", "nth_value"]

collectWindowCalls :: Expr -> [Expr]
collectWindowCalls e = case e of
  WindowCall {} -> [e]
  Subquery _ -> []
  Exists _ -> []
  In s vs (Just _) _ -> collectWindowCalls s ++ concatMap collectWindowCalls vs
  _ -> concatMap collectWindowCalls (children e)

-- | Resolve the window calls of a plain SELECT over its input resolver.
resolveWindow :: Select -> Resolver -> Expr -> IO WinSpec
resolveWindow sel r call = case call of
  WindowCall f mspec mname -> do
    spec <- windowSpecOf sel mspec mname
    forM_ (fArgs f) $ \a -> unless (null (collectWindowCalls a)) $ throwIO (sqlError "42P20" "window function calls cannot be nested")
    let name = fName f
    -- an ordered-set or hypothetical-set aggregate as a window function is not supported (0A000)
    when (fWithinGroup f || name `elem` osaNames) $
      throwIO (featureNotSupported (name ++ " is not supported as a window function"))
    let hostNames = maybe [] (hostAggNames . envHost . mEnv) (rMeter r)
    when (name `elem` windowFunctions && not (windowArity name (length (fArgs f)))) $
      throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
    unless (name `elem` windowFunctions || name `elem` aggregateNames || name `elem` hostNames) $ do
      _ <- resolve r (Call f) Nothing
      throwIO (sqlError "42809" ("OVER specified, but " ++ name ++ " is not a window function nor an aggregate function"))
    -- a window key may not reference an enclosing query's column (deferred, 0A000)
    outerBefore <- readIORef (rOuterReference r)
    writeIORef (rOuterReference r) False
    part <- forM (wsPartition spec) $ \k -> do
      e <- resolveFolded r k Nothing
      either throwIO pure (requireComparable (exType e))
      pure e
    ords <- forM (wsOrder spec) $ \o -> do
      k <- resolveFolded r (oExpr o) Nothing
      either throwIO pure (requireComparable (exType k))
      pure (k, oDesc o, fromMaybe (oDesc o) (oNullsFirst o))
    keyOuter <- readIORef (rOuterReference r)
    writeIORef (rOuterReference r) (outerBefore || keyOuter)
    when keyOuter $ throwIO (featureNotSupported "a window key may not reference an enclosing query's column")
    when (isJust (fFilter f) && fName f `notElem` aggregateNames) $ throwIO (featureNotSupported "FILTER is not implemented for non-aggregate window functions")
    when (fDistinct f) $ throwIO (featureNotSupported "DISTINCT is not implemented for window functions")
    unless (null (fOrder f)) $ throwIO (featureNotSupported "aggregate ORDER BY is not implemented for window functions")
    frame <- forM (wsFrame spec) $ \fr -> do
      let (sk0, ek0) = (fbKind (wfStart fr), fbKind (wfEnd fr))
      when (sk0 == "unbounded_following") $ throwIO (sqlError "42P20" "frame start cannot be UNBOUNDED FOLLOWING")
      when (ek0 == "unbounded_preceding") $ throwIO (sqlError "42P20" "frame end cannot be UNBOUNDED PRECEDING")
      when (sk0 == "current" && ek0 == "preceding") $ throwIO (sqlError "42P20" "frame starting from current row cannot have preceding rows")
      when (sk0 == "following" && ek0 `elem` ["preceding", "current"]) $ throwIO (sqlError "42P20" "frame starting from following row cannot have preceding rows")
      let bound b = case fbOffset b of
            Nothing -> pure (fbKind b, Nothing, Nothing)
            Just ex -> do
              x <- resolve r ex Nothing
              v <- maybe (throwIO (featureNotSupported "frame offsets must be constants")) pure (exFolded x)
              when (isNull v) $ throwIO (sqlError "22004" "frame starting offset must not be null")
              if isInteger (vType v)
                then do
                  when (intOf v < 0) $ throwIO (sqlError "22013" "frame starting offset must not be negative")
                  pure (fbKind b, Just (intOf v), Just v)
                else do
                  when (wfMode fr /= "range") $ throwIO (featureNotSupported "frame offsets must be integer literals")
                  when (decIsNegativeV v) $ throwIO (sqlError "22013" "frame starting offset must not be negative")
                  -- a decimal offset over an integer key has no in_range support (0A000)
                  keyTypes <- forM (wsOrder spec) $ \o -> exType <$> resolve r (oExpr o) Nothing
                  when (any isInteger keyTypes) $ throwIO (featureNotSupported "RANGE with a non-integer offset over an integer key is not supported")
                  pure (fbKind b, Nothing, Just v)
      s <- bound (wfStart fr)
      e <- bound (wfEnd fr)
      let (sk, _, _) = s
          (ek, _, _) = e
      when (sk == "unbounded_following") $ throwIO (sqlError "42P20" "frame start cannot be UNBOUNDED FOLLOWING")
      when (ek == "unbounded_preceding") $ throwIO (sqlError "42P20" "frame end cannot be UNBOUNDED PRECEDING")
      when (sk == "current" && ek == "preceding") $ throwIO (sqlError "42P20" "frame starting from current row cannot have preceding rows")
      when (sk == "following" && ek `elem` ["preceding", "current"]) $ throwIO (sqlError "42P20" "frame starting from following row cannot have preceding rows")
      when (wfMode fr == "groups" && null ords) $ throwIO (sqlError "42P20" "GROUPS mode requires an ORDER BY clause")
      when (wfMode fr == "range" && any (\(_, o, v) -> isJust v && isNothing o || isJust o) [s, e] && length ords /= 1) $
        throwIO (sqlError "42P20" "RANGE with offset PRECEDING/FOLLOWING requires exactly one ORDER BY column")
      when (wfMode fr == "range" && any (\(_, o, v) -> isJust v || isJust o) [s, e]) $ do
        keyTypes <- forM (wsOrder spec) $ \o -> exType <$> resolve r (oExpr o) Nothing
        forM_ keyTypes $ \kt -> unless (isInteger kt || isFloat kt || tKind kt `elem` [KDecimal, KDate, KTimestamp, KTimestamptz, KTime, KInterval]) $
          throwIO (featureNotSupported ("RANGE with offset PRECEDING/FOLLOWING is not supported for column type " ++ typeName kt))
      pure (wfMode fr, s, e, wfExclude fr)
    args <- forM (fArgs f) $ \a -> resolve r a Nothing
    (agg, t) <-
      if name `elem` aggregateNames || name `elem` hostNames
        then do
          (arg, extra) <- case (fStar f, args) of
            (True, _) | name == "count" -> pure (Nothing, Nothing)
            (_, [a]) -> pure (Just a, Nothing)
            (_, [a, d]) -> pure (Just a, Just d)
            _ -> throwIO (undefinedFunction ("function " ++ name ++ " does not exist"))
          filt <- forM (fFilter f) $ \fe -> resolve r fe (Just tBool)
          (specName, rt) <- case (arg, rMeter r) of
            (Nothing, _) -> pure (name, tI64)
            (Just a, Just m) -> resolveAggType m name (exType a)
            (Just a, Nothing) -> (,) name <$> aggResultType name (exType a)
          when (name `elem` ["min", "max"]) $ forM_ arg $ \a -> throwR (collRequire (exColl a))
          pure (Just (AggSpec specName arg (fDistinct f) filt rt extra []), rt)
        else do
          rt <- case name of
            _ | name `elem` ["row_number", "rank", "dense_rank", "ntile"] -> pure tI64
            _ | name `elem` ["percent_rank", "cume_dist"] -> pure tF64
            _ -> case args of
              (a : _) -> pure (exType a)
              [] -> throwIO (undefinedFunction ("function " ++ name ++ "() does not exist"))
          pure (Nothing, rt)
    mapM_ sortTarget part
    mapM_ (\(e, _, _) -> sortTarget e) ords
    pure (WinSpec name args part ords frame agg t)
  _ -> throwIO (sqlError "XX000" "internal: window call expected")

-- | The whole WINDOW clause is validated, referenced or not (PostgreSQL's transformWindowDefinitions):
-- a repeated name is 42P20, and each entry's base-window rules apply.
validateWindowClause :: Select -> IO ()
validateWindowClause sel = do
  let ws = selWindows sel
  forM_ (zip [0 :: Int ..] ws) $ \(i, (n, s)) -> do
    when (n `elem` map fst (take i ws)) $ throwIO (sqlError "42P20" ("window \"" ++ n ++ "\" is already defined"))
    when (isJust (wsBase s)) $ () <$ windowSpecOf sel {selWindows = take i ws} (Just s) Nothing

windowSpecOf :: Select -> Maybe WindowSpec -> Maybe Name -> IO WindowSpec
windowSpecOf sel mspec mname = case (mspec, mname) of
  (_, Just n) -> lookupNamed n
  (Just s, Nothing) -> case wsBase s of
    Nothing -> pure s
    Just b -> do
      base <- lookupNamed b
      unless (null (wsPartition s)) $ throwIO (sqlError "42P20" ("cannot override PARTITION BY clause of window \"" ++ b ++ "\""))
      when (not (null (wsOrder s)) && not (null (wsOrder base))) $ throwIO (sqlError "42P20" ("cannot override ORDER BY clause of window \"" ++ b ++ "\""))
      when (isJust (wsFrame base)) $ throwIO (sqlError "42P20" ("cannot copy window \"" ++ b ++ "\" because it has a frame clause"))
      pure base {wsOrder = if null (wsOrder s) then wsOrder base else wsOrder s, wsFrame = wsFrame s}
  _ -> pure (WindowSpec Nothing [] [] Nothing)
  where
    lookupNamed n = case lookup n (selWindows sel) of
      Just s -> case wsBase s of
        Nothing -> pure s
        Just b | b /= n -> windowSpecOf sel {selWindows = takeWhile ((/= n) . fst) (selWindows sel)} (Just s) Nothing
        _ -> throwIO (sqlError "42704" ("window \"" ++ n ++ "\" does not exist"))
      Nothing -> throwIO (sqlError "42704" ("window \"" ++ n ++ "\" does not exist"))

-- | The window stage: buffer the input, partition and sort per spec (unmetered), and append each
-- spec's per-row result (window_result per row×spec, window_frame_step per folded row).
computeWindows :: Meter -> Frame -> [WinSpec] -> [[Value]] -> IO [[Value]]
computeWindows m frame specs rows = do
  let n = length rows
  -- each spec's arguments (and FILTER), once per input row in input order
  -- (an aggregate window evaluates its operand and FILTER as it folds, below)
  let rowAt = IM.fromList (zip [0 ..] rows)
  argVals <- forM specs $ \sp -> forM rows $ \row -> if isJust (wsAgg sp) then pure ([], True) else do
    setFrame frame row
    as <- mapM (\e -> exRun e m) (wsArgs sp)
    fl <- case wsAgg sp >>= agFilter of
      Just fe -> do
        v <- exRun fe m
        pure (not (isNull v) && boolOf v)
      Nothing -> pure True
    pure (as, fl)
  -- keys per spec, charged once per row per identical-definition group
  keyed <- forM (zip [0 :: Int ..] specs) $ \(si, sp) -> do
    let shared = [j | (j, q) <- zip [0 ..] specs, j < si, sameDef q sp]
    forM rows $ \row -> do
      setFrame frame row
      ps <- mapM (\e -> exRun e m) (wsPart sp)
      os <- mapM (\(e, _, _) -> exRun e m) (wsOrd sp)
      when (null shared) $ do
        mapM_ (\v -> chargeN m (payload v * costHashKey)) ps
        mapM_ (\((e, _, _), v) -> chargeSortKey m e v) (zip (wsOrd sp) os)
      -- a collated ORDER BY key orders by its sort key
      os' <- forM (zip (wsOrd sp) os) $ \((e, _, _), v) -> do
        c <- keyCollation m e
        maybe (pure v) (\cc -> if isNull v then pure v else decorateKey cc v) c
      pure (ps, os')
  -- the partition tables (memory.md §6.2): one entry per partition of each shared partition/sort
  -- group, released when the window stage completes
  partHeld <- if not (memActive m) then pure 0 else do
    let owners = [(sp, ks) | (si, (sp, ks)) <- zip [0 :: Int ..] (zip specs keyed), null [j | (j, q) <- zip [0 ..] specs, j < si, sameDef q sp]]
        partKeys ks = map (fst . snd) (foldl (\acc (i, k) -> if any (\(_, (k', _)) -> length k' == length k && and (zipWith rowEqV k' k)) acc then acc else acc ++ [(i, (k, ()))]) [] (zip [0 :: Int ..] (map fst ks)))
        rowEqV a b = (isNull a && isNull b) || (not (isNull a) && not (isNull b) && compareValues a b == EQ)
    fmap sum . forM owners $ \(sp, ks) -> do
      let bytes = sum [entryBytes k | k <- partKeys ks]
      admitBytes m "window partition entries" bytes
      -- a collated window order's decorations (its keys are already sort keys here, §6.8)
      colls <- mapM (\(e, _, _) -> keyCollation m e) (wsOrd sp)
      decs <- forM ks $ \(_, os') -> do
        let b = sum [valueBytes v | (v, c) <- zip os' colls, isJust c, not (isNull v)]
        admitBytes m "window decoration" b
        pure b
      pure (bytes + sum decs)
  results <- forM (zip3 specs argVals keyed) $ \(sp, avs, ks) -> do
    out <- newIORef (M.empty :: M.Map Int Value)
    let parts = partitionsOf [(i, fst k) | (i, k) <- zip [0 ..] ks]
    forM_ parts $ \idxs -> do
      let ordKey i = snd (ks !! i)
          cmpRows a b = mconcat [orderCmp d nf x y | ((_, d, nf), x, y) <- zip3 (wsOrd sp) (ordKey a) (ordKey b)]
          sorted = sortBy (\a b -> cmpRows a b <> compare a b) idxs
          arr = sorted
          len = length arr
          peerEq a b = cmpRows a b == EQ
          groupsL = groupPeers peerEq arr
          groupOf = M.fromList [(i, g) | (g, grp) <- zip [0 ..] groupsL, i <- grp]
          groupStart = scanl (+) 0 (map length groupsL)
          posOf = M.fromList (zip arr [0 ..])
      let pickFrame survivors f = case f survivors of
            [q] -> castValue Nothing (head (fst (avs !! (arr !! q)))) (wsType sp)
            _ -> pure (nullOf (wsType sp))
          -- the value functions evaluate their operand for every row of the partition: its operand
          -- cache, released once the partition's results are computed (memory.md §6.8)
          valueCache = sum [valueBytes v | wsName sp `elem` ["lag", "lead", "first_value", "last_value", "nth_value"], i <- arr, (v : _) <- [fst (avs !! i)]]
      forM_ arr $ \i -> when (wsName sp `elem` ["lag", "lead", "first_value", "last_value", "nth_value"]) $
        case fst (avs !! i) of
          (v : _) -> admitBytes m "window operand cache" (valueBytes v)
          _ -> pure ()
      forM_ (zip [0 :: Int ..] arr) $ \(p, i) -> do
        let g = groupOf M.! i
            gs = groupStart !! g
            ge = groupStart !! (g + 1)
            frameRange = frameBounds sp len p gs ge g groupStart (map ordKey arr)
            survivors = excluded sp p gs ge frameRange
        v <- case wsName sp of
          "row_number" -> pure (vInt tI64 (fromIntegral (p + 1)))
          "rank" -> pure (vInt tI64 (fromIntegral (gs + 1)))
          "dense_rank" -> pure (vInt tI64 (fromIntegral (g + 1)))
          "percent_rank" -> pure (vFloat tF64 (if len <= 1 then 0 else fromIntegral gs / fromIntegral (len - 1)))
          "cume_dist" -> pure (vFloat tF64 (fromIntegral ge / fromIntegral len))
          "ntile" -> do
            let nv = head (fst (avs !! i))
            when (isNull nv) $ pure ()
            let k = intOf nv
            when (not (isNull nv) && k <= 0) $ throwIO (sqlError "22014" "argument of ntile must be greater than zero")
            pure $ if isNull nv then nullOf tI64 else vInt tI64 (ntileOf (fromIntegral len) (fromIntegral k) (fromIntegral p))
          nm | nm `elem` ["lag", "lead"] -> do
            let as = fst (avs !! i)
                off = if length as >= 2 then (if isNull (as !! 1) then Nothing else Just (fromIntegral (intOf (as !! 1)))) else Just 1
                target = fmap (\o -> if nm == "lag" then p - o else p + o) off
            case target of
              Nothing -> pure (nullOf (wsType sp))
              Just tp
                | tp >= 0 && tp < len -> castValue Nothing (head (fst (avs !! (arr !! tp)))) (wsType sp)
                | length as >= 3 -> castValue Nothing (as !! 2) (wsType sp)
                | otherwise -> pure (nullOf (wsType sp))
          "first_value" -> pickFrame survivors (\xs -> take 1 xs)
          "last_value" -> pickFrame survivors (\xs -> take 1 (reverse xs))
          "nth_value" -> do
            let nv = (fst (avs !! i)) !! 1
            when (not (isNull nv) && intOf nv < 1) $ throwIO (sqlError "22016" "argument of nth_value must be greater than zero")
            if isNull nv then pure (nullOf (wsType sp)) else pickFrame survivors (\xs -> take 1 (drop (fromIntegral (intOf nv) - 1) xs))
          _ -> pure (nullOf (wsType sp))
        modifyIORef' out (M.insert i v)
      releaseBytes m "window operand cache" valueCache
      -- aggregate windows fold over their frames
      forM_ (wsAgg sp) $ \agg -> do
        -- each row's operand is evaluated once, when first folded (cached); a FILTER is evaluated
        -- at every frame row it visits, and forces the naive re-fold on an explicit frame (window.md §8)
        cache <- newIORef (IM.empty :: IM.IntMap [Value])
        -- query memory (§6.3, §6.8): an explicit frame's operand cache, and what the accumulator
        -- retains, released when it is discarded
        cacheHeld <- newIORef (0 :: Int64)
        accHeld <- newIORef (0 :: Int64)
        let unfiltered = isNothing (agFilter agg)
            dropAcc = readIORef accHeld >>= releaseBytes m "window accumulator" >> writeIORef accHeld 0
            argsAt i = do
              c <- readIORef cache
              case IM.lookup i c of
                Just as -> pure as
                Nothing -> do
                  setFrame frame (rowAt IM.! i)
                  as <- mapM (\e -> exRun e m) (wsArgs sp)
                  modifyIORef' cache (IM.insert i as)
                  when (isJust (wnFrame sp)) $ case as of
                    (v : _) -> admitBytes m "window operand cache" (valueBytes v) >> modifyIORef' cacheHeld (+ valueBytes v)
                    _ -> pure ()
                  pure as
            passAt i = case agFilter agg of
              Nothing -> pure True
              Just fe -> do
                setFrame frame (rowAt IM.! i)
                v <- exRun fe m
                pure (not (isNull v) && boolOf v)
            expanding = case wnFrame sp of
              Nothing -> True
              Just (_, (sk, _, _), _, ex) -> sk == "unbounded_preceding" && ex == "none" && unfiltered
            ranges = [ let g = groupOf M.! i; gs = groupStart !! g; ge = groupStart !! (g + 1) in excluded sp p gs ge (frameBounds sp len p gs ge g groupStart (map ordKey arr)) | (p, i) <- zip [0 ..] arr]
            foldOne st q = do
              chargeN m costWindowFrameStep
              guard m
              let i = arr !! q
              fl <- passAt i
              if not fl
                then pure st
                else do
                  as <- argsAt i
                  let v = if null as then vBool True else head as
                      x = if length as > 1 then Just (as !! 1) else Nothing
                  st' <- accumulate m agg st v x
                  let b = retainedBytes agg v x
                  when (b > 0) $ admitBytes m "window accumulator" b >> modifyIORef' accHeld (+ b)
                  pure st'
        if expanding
          then do
            stRef <- newIORef (emptyAgg, 0 :: Int)
            forM_ (zip [0 :: Int ..] arr) $ \(p, i) -> do
              let hiP = case ranges !! p of
                    [] -> 0
                    qs -> last qs + 1
              (st, done) <- readIORef stRef
              st' <- foldM foldOne st [done .. hiP - 1]
              writeIORef stRef (st', max done hiP)
              v <- finalizeAggM m agg st'
              modifyIORef' out (M.insert i v)
          else
            if agName agg == "count" && unfiltered && maybe False (\(_, _, _, ex) -> ex == "none") (wnFrame sp)
              then do
                -- a moving count un-folds its left edge (window.md §6/§8)
                stRef <- newIORef (0 :: Integer, 0 :: Int, 0 :: Int)
                forM_ (zip [0 :: Int ..] arr) $ \(p, i) -> do
                  let qs = ranges !! p
                      (lo, hi) = case qs of
                        [] -> let (l, _) = frameBoundsAt p in (l, l)
                        _ -> (head qs, last qs + 1)
                      frameBoundsAt q = let g = groupOf M.! (arr !! q); gs = groupStart !! g; ge = groupStart !! (g + 1) in frameBounds sp len q gs ge g groupStart (map ordKey arr)
                      counted q = argsAt (arr !! q) >>= \as -> pure (null as || not (isNull (head as)))
                  (c0, curLo, curHi) <- readIORef stRef
                  let (c1, startLo, startHi) = if lo >= curHi then (0, lo, lo) else (c0, curLo, curHi)
                  c2 <- foldM (\c q -> do chargeN m costWindowFrameStep; guard m; k <- counted q; pure (if k then c - 1 else c)) c1 [startLo .. lo - 1]
                  c3 <- foldM (\c q -> do chargeN m costWindowFrameStep; guard m; k <- counted q; pure (if k then c + 1 else c)) c2 [max startHi lo .. hi - 1]
                  writeIORef stRef (c3, lo, max hi startHi)
                  modifyIORef' out (M.insert i (vInt tI64 (fromInteger c3)))
              else
                if unfiltered && maybe False (\(_, _, _, ex) -> ex == "none") (wnFrame sp)
                  then do
                    -- carry the accumulator while the frame's left edge stays; re-fold when it advances
                    stRef <- newIORef (emptyAgg, -1 :: Int, 0 :: Int)
                    forM_ (zip [0 :: Int ..] arr) $ \(p, i) -> do
                      let qs = ranges !! p
                      (st0, curLo, curHi) <- readIORef stRef
                      st <- case qs of
                        [] -> pure emptyAgg
                        _ -> do
                          let lo = head qs
                              hi = last qs + 1
                          if lo == curLo && hi >= curHi
                            then foldM foldOne st0 [curHi .. hi - 1] >>= \x -> writeIORef stRef (x, lo, hi) >> pure x
                            else dropAcc >> foldM foldOne emptyAgg [lo .. hi - 1] >>= \x -> writeIORef stRef (x, lo, hi) >> pure x
                      v <- finalizeAggM m agg st
                      modifyIORef' out (M.insert i v)
                  else forM_ (zip [0 :: Int ..] arr) $ \(p, i) -> do
                    st <- foldM foldOne emptyAgg (ranges !! p)
                    v <- finalizeAggM m agg st
                    -- a re-folded frame's accumulator is discarded after its row's result
                    dropAcc
                    modifyIORef' out (M.insert i v)
        -- the partition's pass ends: its accumulator, then its operand cache
        dropAcc
        readIORef cacheHeld >>= releaseBytes m "window operand cache"
    readIORef out
  ext <- forM (zip [0 :: Int ..] rows) $ \(i, row) -> do
    vs <- forM results $ \res -> do
      chargeN m costWindowResult
      guard m
      let v = res M.! i
      -- each result appended to its buffered row (memory.md §5.1)
      when (memActive m) $ admitBytes m "window result" (valueBytes v)
      pure v
    pure (row ++ vs)
  releaseBytes m "window partition entries" partHeld
  pure ext
  where
    sameDef a b = and (zipWith structEqE (wsPart a) (wsPart b)) && length (wsPart a) == length (wsPart b) && length (wsOrd a) == length (wsOrd b) && and [structEqE x y && d1 == d2 && n1 == n2 | ((x, d1, n1), (y, d2, n2)) <- zip (wsOrd a) (wsOrd b)]
    structEqE x y = case (exNode x, exNode y) of
      (NColumn i, NColumn j) -> i == j
      _ -> False
    orderCmp desc nullsFirst x y
      | isNull x && isNull y = EQ
      | isNull x = if nullsFirst then LT else GT
      | isNull y = if nullsFirst then GT else LT
      | otherwise = let o = compareValues x y in if desc then invert o else o
    invert o = case o of
      LT -> GT
      GT -> LT
      EQ -> EQ
    ntileOf len k p =
      let base = len `div` k
          extra = len `mod` k
          bigSize = base + 1
          bigRows = extra * bigSize
       in if p < bigRows then fromIntegral (p `div` bigSize + 1) else fromIntegral (extra + (p - bigRows) `div` max 1 base + 1) :: Int64

-- | Insertion-ordered partitions by value-canonical key equality.
partitionsOf :: [(Int, [Value])] -> [[Int]]
partitionsOf = go []
  where
    go acc [] = map (reverse . snd) (reverse acc)
    go acc ((i, k) : rest) = case break (\(k', _) -> rowEq k' k) acc of
      (before, (k', is) : after) -> go (before ++ (k', i : is) : after) rest
      _ -> go ((k, [i]) : acc) rest

groupPeers :: (Int -> Int -> Bool) -> [Int] -> [[Int]]
groupPeers _ [] = []
groupPeers eq (x : xs) = let (same, rest) = span (eq x) xs in (x : same) : groupPeers eq rest

-- | The frame [lo, hi) of position p (window.md §6), as a position list.
frameBounds :: WinSpec -> Int -> Int -> Int -> Int -> Int -> [Int] -> [[Value]] -> (Int, Int)
frameBounds sp len p gs ge g groupStart keys = case wnFrame sp of
  Nothing -> if null (wsOrd sp) then (0, len) else (0, ge)
  Just (mode, (sk, soff, sval), (ek, eoff, eval'), _) ->
    let nGroups = length groupStart - 1
        groupEnd x = groupStart !! (min nGroups (max 0 x + 1))
        groupBegin x = groupStart !! (min nGroups (max 0 x))
        lo = case (mode, sk) of
          (_, "unbounded_preceding") -> 0
          ("rows", "preceding") -> p - off soff
          ("rows", "following") -> p + off soff
          ("rows", _) -> p
          ("groups", "preceding") -> if g - off soff < 0 then 0 else groupBegin (g - off soff)
          ("groups", "following") -> if g + off soff >= nGroups then len else groupBegin (g + off soff)
          ("groups", _) -> gs
          ("range", "current") -> gs
          ("range", k) -> rangeEdge True k sval
          _ -> p
        hi = case (mode, ek) of
          (_, "unbounded_following") -> len
          ("rows", "preceding") -> p - off eoff + 1
          ("rows", "following") -> p + off eoff + 1
          ("rows", _) -> p + 1
          ("groups", "preceding") -> if g - off eoff < 0 then 0 else groupEnd (g - off eoff)
          ("groups", "following") -> if g + off eoff >= nGroups then len else groupEnd (g + off eoff)
          ("groups", _) -> ge
          ("range", "current") -> ge
          ("range", k) -> rangeEdge False k eval'
          _ -> p + 1
     in (max 0 (min len lo), max 0 (min len hi))
  where
    off = maybe 0 fromIntegral
    -- value offsets over the single ORDER BY key (in its sort direction)
    rangeEdge isStart kind mv = case (wsOrd sp, mv) of
      ([(_, desc, nullsFirst)], Just ov) ->
        let cur = head (keys !! p)
         in if isNull cur
              then if isStart then gs else ge
              else
                let bound = shift cur ov (if (kind == "preceding") /= desc then -1 else 1)
                    key x = head (keys !! x)
                    -- position-space test: does row x sort before the bound?
                    before x
                      | isNull (key x) = nullsFirst
                      | otherwise = let o = compareValues (key x) bound in if desc then o == GT else o == LT
                    atOrBefore x
                      | isNull (key x) = nullsFirst
                      | otherwise = let o = compareValues (key x) bound in if desc then o /= LT else o /= GT
                 in if isStart then length (takeWhile before [0 .. len - 1]) else length (takeWhile atOrBefore [0 .. len - 1])
      _ -> if isStart then gs else ge
    shift v ov sign = case (vDatum v, vDatum ov) of
      (DInt a, DInt b) -> Value (vType v) (DInt (a + sign * b))
      (DFloat a, _) -> Value (vType v) (DFloat (a + fromIntegral sign * asDouble ov))
      _ ->
        let a = asDec v
            b = asDec ov
         in vDec (if sign > 0 then decAddUncapped a b else decAddUncapped a (decNegate b))
    asDouble x = case vDatum x of
      DFloat f -> f
      DInt i -> fromIntegral i
      DDec d -> read (decRender d)
      _ -> 0
    asDec x = case vDatum x of
      DInt i -> decFromInteger (toInteger i)
      DDec d -> d
      _ -> decFromInteger 0

-- | Apply EXCLUDE to a frame, returning the surviving positions in order.
excluded :: WinSpec -> Int -> Int -> Int -> (Int, Int) -> [Int]
excluded sp p gs ge (lo, hi) =
  let ex = case wnFrame sp of
        Just (_, _, _, e) -> e
        Nothing -> ""
      inFrame = [lo .. hi - 1]
   in case ex of
        "current" -> filter (/= p) inFrame
        "group" -> filter (\q -> q < gs || q >= ge) inFrame
        "ties" -> filter (\q -> q == p || q < gs || q >= ge) inFrame
        _ -> inFrame

-- Schema introspection (introspection.md §5) --------------------------------------------------------

-- | The session-local temp domain's objects (temp-tables.md §3): temp tables, the sequences they own,
-- and the views over them.
tempDomain, mainDomain :: Snapshot -> Snapshot
tempDomain snap = snap {snTables = M.filter tblTemp (implicitTables snap), snSequences = M.filter (seqTemp snap) (snSequences snap), snViews = M.filter (viewTemp snap) (snViews snap), snTypes = M.empty}
mainDomain snap = snap {snTables = M.filter (not . tblTemp) (implicitTables snap), snSequences = M.filter (not . seqTemp snap) (snSequences snap), snViews = M.filter (not . viewTemp snap) (snViews snap)}

seqTemp :: Snapshot -> Sequence -> Bool
seqTemp snap q = case seqOwner q of
  Just (o, _) -> maybe False tblTemp (M.lookup o (snTables snap))
  Nothing -> False

-- | A view over a temp table (or a temp view) is temporary.
viewTemp :: Snapshot -> View -> Bool
viewTemp snap v = go (5 :: Int) v
  where
    go 0 _ = False
    go k w = viewFlags w .&. 4 /= 0 || or [dep k d | d <- viewDeps w]
    dep k (kind, n) = case kind of
      0 -> maybe False tblTemp (M.lookup n (snTables snap))
      1 -> maybe False (go (k - 1)) (M.lookup n (snViews snap))
      _ -> False

catalogNames :: [Name]
catalogNames = ["jed_tables", "jed_columns", "jed_indexes", "jed_constraints", "jed_sequences", "jed_types", "jed_type_fields", "jed_views", "jed_statistics", "jed_matviews"]

catalogColumns :: Name -> [(Name, SqlType)]
catalogColumns = \case
  "jed_tables" -> [("name", tText)]
  "jed_columns" -> [("table_name", tText), ("name", tText), ("ordinal", tI32), ("type", tText), ("not_null", tBool), ("pk_ordinal", tI32), ("column_default", tText), ("identity_generation", tText), ("generation_expression", tText), ("generation_kind", tText)]
  "jed_indexes" -> [("name", tText), ("table_name", tText), ("columns", tArray tText), ("is_unique", tBool), ("method", tText), ("predicate", tText), ("descending", tArray tBool), ("nulls_first", tArray tBool)]
  "jed_constraints" -> [("name", tText), ("table_name", tText), ("type", tText), ("columns", tArray tText), ("expression", tText), ("ref_table", tText), ("ref_columns", tArray tText), ("operators", tArray tText), ("match_type", tText)]
  "jed_sequences" -> [("name", tText), ("start_value", tI64), ("min_value", tI64), ("max_value", tI64), ("increment_by", tI64), ("cycle", tBool), ("cache_size", tI64), ("last_value", tI64), ("owned_by_table", tText), ("owned_by_column", tText)]
  "jed_types" -> [("name", tText), ("kind", tText)]
  "jed_type_fields" -> [("type_name", tText), ("name", tText), ("ordinal", tI32), ("type", tText), ("not_null", tBool)]
  "jed_views" -> [("name", tText), ("definition", tText), ("columns", tArray tText), ("check_option", tText), ("security_barrier", tBool), ("security_invoker", tBool)]
  "jed_matviews" -> [("name", tText), ("definition", tText), ("columns", tArray tText), ("populated", tBool)]
  "jed_statistics" -> [("table_name", tText), ("column_name", tText), ("analyzed_rows", tI64), ("is_stale", tBool), ("null_count", tI64), ("distinct_count", tI64), ("sample_rows", tI64), ("average_width", tI64), ("mcv_count", tI32), ("histogram_count", tI32), ("term_count", tI32)]
  _ -> []

-- | A built-in catalog relation's row generator over the pinned snapshot, rows in the documented
-- deterministic order.
catalogRelation :: Name -> Maybe (QCtx -> IO (IO [[Value]]))
catalogRelation name
  | name `notElem` catalogNames = Nothing
  | otherwise = Just $ \ctx -> do
      let snap = qcSnapshot ctx
          tables = sortOn (encode . tblName) (M.elems (snTables snap))
          -- a materialized view is neither a jed_tables nor a jed_views row (materialized-views.md §10)
          views = sortOn (encode . viewName) [v | v <- M.elems (snViews snap), not (viewMaterialized v)]
          matviews = sortOn (encode . viewName) [v | v <- M.elems (snViews snap), viewMaterialized v]
      case name of
        "jed_tables" -> pure (pure [[vText (tblName t)] | t <- tables, not (isMatview snap (tblName t))])
        "jed_matviews" -> pure . pure $
          [[vText (viewName v), vText (viewDefinition v), textArray (map vcName (viewColumns v)), vBool (viewPopulated v)] | v <- matviews]
        "jed_columns" -> do
          viewRows <- fmap concat . forM views $ \v -> do
            p <- planStatement ctx {qcCtes = M.empty, qcOuter = Nothing, qcSnapshot = fromMaybe (qcSnapshot ctx) (qcCatalogBase ctx)} (viewQuery v)
            pure
              [ [vText (viewName v), vText (vcName vc), i32 i, vText (typeName (if tKind ty == KUnknown then tText else ty)), vBool False, nullOf tI32, maybe (nullOf tText) vText (vcDefault vc), nullOf tText, nullOf tText, nullOf tText]
              | (i, vc, ty) <- zip3 [1 ..] (viewColumns v) (plTypes p)
              ]
          pure . pure $
            [ [ vText (tblName t), vText (colName c), i32 i, vText (declaredTypeName (colType c)), vBool (colNotNull c)
              , maybe (nullOf tI32) (\k -> i32 (k + 1)) (lookup (i - 1) (zip (tblPrimaryKey t) [0 ..]))
              , maybe (nullOf tText) vText (colDefault c >>= defaultText)
              , case colIdentity c of 2 -> vText "ALWAYS"; 1 -> vText "BY DEFAULT"; _ -> nullOf tText
              , maybe (nullOf tText) (vText . fst) (colGenerated c)
              , if isJust (colGenerated c) then vText (if colVirtual c then "VIRTUAL" else "STORED") else nullOf tText
              ]
            | t <- tables
            , (i, c) <- zip [1 ..] (tblColumns t)
            ] ++ viewRows
        "jed_indexes" -> pure . pure $
          [ [ vText (ixName ix), vText (tblName t), textArray [keyName t k | k <- ixKeys ix], vBool (ixUnique ix)
            , vText (case ixKind ix of 1 -> "gin"; 2 -> "gist"; _ -> "btree")
            , maybe (nullOf tText) (vText . fst) (ixPredicate ix)
            , boolArray [ixKind ix == 0 && ikDesc k | k <- ixKeys ix], boolArray [ixKind ix == 0 && ikNullsFirst k | k <- ixKeys ix]
            ]
          | t <- tables
          , ix <- tblIndexes t
          ]
        "jed_constraints" -> pure . pure . concat $
          [ [ [vText (chkName c), vText (tblName t), vText "check", nullOf (tArray tText), vText (chkText c), nullOf tText, nullOf (tArray tText), nullOf (tArray tText), nullOf tText] | c <- tblChecks t ]
              ++ [ [vText (ixName ix), vText (tblName t), vText "unique", textArray [keyName t k | k <- ixKeys ix], nullOf tText, nullOf tText, nullOf (tArray tText), nullOf (tArray tText), nullOf tText] | ix <- tblIndexes t, ixConstraint ix, ixUnique ix ]
              ++ [ [ vText (fkName fk), vText (tblName t), vText "foreign_key", textArray [colName (tblColumns t !! o) | o <- fkLocal fk], nullOf tText, vText (fkParent fk)
                   , textArray [maybe "?" (\pt -> colName (tblColumns pt !! o)) (lookupTable snap (fkParent fk)) | o <- fkReferenced fk], nullOf (tArray tText), vText (if fkMatchFull fk then "full" else "simple") ]
                 | fk <- tblForeignKeys t ]
              ++ [ [vText (ixName ix), vText (tblName t), vText "exclude", textArray [keyName t k | k <- ixKeys ix], maybe (nullOf tText) (vText . fst) (ixPredicate ix), nullOf tText, nullOf (tArray tText), textArray (ixExclude ix), nullOf tText] | ix <- tblIndexes t, not (null (ixExclude ix)) ]
          | t <- tables
          ]
        "jed_sequences" -> pure . pure $
          [ [ vText (seqName q), i64 (seqStart q), i64 (seqMin q), i64 (seqMax q), i64 (seqIncrement q), vBool (seqCycle q), i64 (seqCache q)
            , if seqCalled q then i64 (seqLast q) else nullOf tI64
            , maybe (nullOf tText) (vText . fst) (seqOwner q)
            , maybe (nullOf tText) (\(o, ci) -> maybe (nullOf tText) (\ot -> vText (colName (tblColumns ot !! ci))) (lookupTable snap o)) (seqOwner q)
            ]
          | q <- sortOn (encode . seqName) (M.elems (snSequences snap))
          ]
        "jed_types" -> pure . pure $ [[vText n, vText "composite"] | n <- sortOn encode (M.keys (snTypes snap))]
        "jed_type_fields" -> pure . pure $
          [ [vText n, vText (fieldName f), i32 i, vText (declaredTypeName (fieldType f)), vBool (fieldNotNull f)]
          | (n, ty) <- sortOn (encode . fst) (M.toList (snTypes snap))
          , (i, f) <- zip [1 ..] (tFields ty)
          ]
        "jed_views" -> pure . pure $
          [ [ vText (viewName v), vText (viewDefinition v), textArray (map vcName (viewColumns v))
            , vText (case viewCheckOption v of 1 -> "LOCAL"; 2 -> "CASCADED"; _ -> "NONE")
            , vBool (viewFlags v .&. 1 /= 0), vBool (viewFlags v .&. 2 /= 0)
            ]
          | v <- views
          ]
        "jed_statistics" -> pure . pure $
          [ [ vText (tblName t)
            , vText (colName (tblColumns t !! o))
            , vInt tI64 (csAnalyzed f)
            , vBool (csStale f)
            , vInt tI64 (csNulls f)
            , maybe (nullOf tI64) (vInt tI64) (csDistinct f)
            , vInt tI64 (fromIntegral (csSampleRows f))
            , maybe (nullOf tI64) (vInt tI64) (averageWidth f)
            , vInt tI32 (fromIntegral (length (csMcv f)))
            , vInt tI32 (fromIntegral (length (csHistogram f)))
            , maybe (nullOf tI32) (vInt tI32 . fromIntegral . length . tsEntries) (csTerms f)
            ]
          | t <- tables
          , (o, f) <- M.toAscList (tblStats t)
          , o < length (tblColumns t)
          ]
        _ -> pure (pure [])
  where
    i32 :: Int -> Value
    i32 = vInt tI32 . fromIntegral
    i64 :: Integer -> Value
    i64 = vInt tI64 . fromIntegral
    textArray xs = vArray (tArray tText) (if null xs then arrayEmpty else SqlArr [length xs] [1] (map vText xs))
    boolArray xs = vArray (tArray tBool) (if null xs then arrayEmpty else SqlArr [length xs] [1] (map vBool xs))
    keyName t k = if ikColumn k >= 0 then colName (tblColumns t !! ikColumn k) else maybe "expr" fst (ikExpr k)

-- | A column default's canonical SQL text (introspection.md §5): an expression's stored text, a
-- constant as a SQL literal; NULL for DEFAULT NULL.
defaultText :: DefaultValue -> Maybe String
defaultText = \case
  DefExpr txt _ -> Just txt
  DefConst v
    | isNull v -> Nothing
    | isInteger (vType v) || tKind (vType v) `elem` [KDecimal, KBool] -> Just (renderValue utcZone v)
    | otherwise -> Just ("'" ++ concatMap (\ch -> if ch == '\'' then "''" else [ch]) (renderValue utcZone v) ++ "'")

-- Body pushdown (planner.md §3.2 body form) --------------------------------------------------------

-- | Move each pushdown-safe WHERE conjunct over pushable output columns of one derived FROM item
-- into that item's body, which is then planned from its syntax with the extended WHERE.
pushIntoBodies :: QCtx -> Select -> IO (Select, [(Name, Name)])
pushIntoBodies ctx sel0 = case selWhere sel0 of
  Nothing | not (any hasOn (selFrom sel0)) -> pure (sel0, [])
  _ -> do
    -- a view reference takes a pushed conjunct like a derived table (planner.md §3.4): convert it,
    -- push, and restore the references that received nothing
    let viewOf f = case f of
          FTable qn alias cols
            | length qn == 1 || take 1 qn `elem` [["main"], ["temp"]]
            , not (M.member (last qn) (qcCtes ctx))
            , Nothing <- lookupTable (qcSnapshot ctx) (last qn)
            , Just v <- M.lookup (last qn) (snViews (qcSnapshot ctx)) ->
                Just (fromMaybe (last qn) alias, v, FDerived (viewQuery v) (Just (fromMaybe (last qn) alias)) (cols ++ drop (length cols) (map vcName (viewColumns v))) False)
          _ -> Nothing
        convert f = case f of
          FJoin l r k on u n -> FJoin (convert l) (convert r) k on u n
          FGrouped inner a cl -> FGrouped (convert inner) a cl
          _ | Just (_, _, d) <- viewOf f -> d
          other -> other
        originals = [(lab, (vname, f)) | f <- concatMap leavesV (selFrom sel0), Just (lab, v, _) <- [viewOf f], let vname = viewName v]
        leavesV f = case f of
          FJoin l r _ _ _ _ -> leavesV l ++ leavesV r
          FGrouped inner _ _ -> leavesV inner
          other -> [other]
        sel1 = sel0 {selFrom = map convert (selFrom sel0)}
    (sel2w, movedW) <- pushIntoBodies0 ctx sel1
    (sel2, movedO) <- pushOnIntoBodies ctx sel2w
    let movedLabels = movedW ++ movedO
        restore f = case f of
          FJoin l r k on u n -> FJoin (restore l) (restore r) k on u n
          FGrouped inner a cl -> FGrouped (restore inner) a cl
          FDerived _ (Just lab) _ _ | Just (_, orig) <- lookup lab originals, lab `notElem` movedLabels -> orig
          other -> other
        kept = [(lab, vname) | (lab, (vname, _)) <- originals, lab `elem` movedLabels]
    pure (sel2 {selFrom = map restore (selFrom sel2)}, kept)

hasOn :: From -> Bool
hasOn f = case f of
  FJoin l r _ on _ _ -> isJust on || hasOn l || hasOn r
  FGrouped inner _ _ -> hasOn inner
  _ -> False

-- | ON conjuncts move into a derived body like WHERE conjuncts (planner.md §3.2): an inner join's
-- conjunct over one side's derived item, a LEFT JOIN's over its right side, a RIGHT JOIN's over
-- its left. Each is pushed by the WHERE machinery over that item alone, once ownership is settled
-- against every FROM item.
pushOnIntoBodies :: QCtx -> Select -> IO (Select, [Name])
pushOnIntoBodies ctx sel = do
  let leaves f = case f of
        FJoin l r _ _ _ _ -> leaves l ++ leaves r
        FGrouped inner _ _ -> leaves inner
        other -> [other]
      allItems = concatMap leaves (selFrom sel)
      labelOf f = case f of
        FTable qn alias _ -> Just (fromMaybe (last qn) alias)
        FDerived _ alias _ _ -> alias
        FFunction fc alias _ _ _ -> Just (fromMaybe (fName fc) alias)
        _ -> Nothing
  movedRef <- newIORef []
  let ownerOf c = do
        let refs = columnRefs c
            labs = [l | Just l <- map labelOf allItems]
        quals <- forM refs $ \(q, nm) -> case q of
          Just l -> pure (if l `elem` labs then Just l else Nothing)
          Nothing -> do
            owners <- fmap concat . forM allItems $ \f -> case f of
              FDerived st _ cols _ -> do
                ns <- (Just . (\p -> cols ++ drop (length cols) (plNames p)) <$> planStatement ctx {qcOuter = Nothing} st) `catch` \(_ :: SqlError) -> pure Nothing
                pure [l | Just l <- [labelOf f], maybe True (nm `elem`) ns]
              FTable qn _ cols -> pure [l | Just l <- [labelOf f], maybe True (\t -> nm `elem` (cols ++ drop (length cols) (map colName (tblColumns t)))) (lookupTable (qcSnapshot ctx) (last qn))]
              _ -> pure [l | Just l <- [labelOf f]]
            pure (case owners of
              [l] -> Just l
              _ -> Nothing)
        pure $ case quals of
          (Just l : rest) | not (null refs) && all (== Just l) rest -> Just l
          _ -> Nothing
      pushOne side c = do
        owner <- ownerOf c
        case owner of
          Nothing -> pure Nothing
          Just l -> case [f | f@(FDerived _ (Just l') _ _) <- side, l' == l] of
            [d] -> do
              (s', moved) <- pushIntoBodies0 ctx (Select [Item (Star []) Nothing] Nothing [] Nothing Nothing False [] [] Nothing [] [] False) {selFrom = [d], selWhere = Just c}
              case (selFrom s', moved, selWhere s') of
                ([d'], [_], Nothing) -> pure (Just (l, d'))
                _ -> pure Nothing
            _ -> pure Nothing
      replaceItem l d' f = case f of
        FDerived _ (Just l') _ _ | l' == l -> d'
        FJoin a b k on u n -> FJoin (replaceItem l d' a) (replaceItem l d' b) k on u n
        FGrouped inner a cl -> FGrouped (replaceItem l d' inner) a cl
        other -> other
      go f = case f of
        FJoin l r kind (Just on) u n | null u && not n && kind /= "full" -> do
          l1 <- go l
          r1 <- go r
          let allowed = case kind of
                "left" -> concatMap leaves [r1]
                "right" -> concatMap leaves [l1]
                _ -> concatMap leaves [l1, r1]
          (kept, joinedRev) <- foldM (\(kp, cur) c -> do
              res <- pushOne (concatMap leaves [cur]) c
              case res of
                Just (lab, d') | lab `elem` [x | Just x <- map labelOf allowed] -> do
                  modifyIORef' movedRef (lab :)
                  pure (kp ++ [Left c], replaceItem lab d' cur)
                _ -> pure (kp ++ [Right c], cur)) ([], FJoin l1 r1 kind (Just on) u n) (conjuncts on)
          -- a moved conjunct stays in the ON as a marker the planner skips: the hash-join gate
          -- still reads the authored ON (planner.md §4 rule 3)
          let kept' = [either (Stored movedOnMarker) id c | c <- kept]
              residual = [c | Right c <- kept]
              onExpr = case (residual, [c | Left c <- kept]) of
                -- nothing moved: the ON stays as written (EXPLAIN prints its written tree)
                (_, []) | not (null residual) -> on
                ([], []) -> Lit LWord "true"
                ([], _) -> foldl1 (Binary "and") kept'
                _ -> foldl1 (Binary "and") kept'
          case joinedRev of
            FJoin l2 r2 _ _ _ _ -> pure (FJoin l2 r2 kind (Just onExpr) u n)
            other -> pure other
        FJoin l r kind on u n -> (\a b -> FJoin a b kind on u n) <$> go l <*> go r
        FGrouped inner a cl -> (\x -> FGrouped x a cl) <$> go inner
        other -> pure other
  froms <- mapM go (selFrom sel)
  moved <- readIORef movedRef
  pure (sel {selFrom = froms}, nub moved)

-- | Wraps an ON conjunct already moved into a derived body (see 'pushOnIntoBodies').
movedOnMarker :: String
movedOnMarker = "$movedOn"

stripMovedOn :: Expr -> Expr
stripMovedOn e0 = fromMaybe (Lit LWord "true") (go e0)
  where
    go e = case e of
      Binary "and" a b -> case (go a, go b) of
        (Nothing, y) -> y
        (x, Nothing) -> x
        (Just x, Just y) -> Just (Binary "and" x y)
      Stored mk _ | mk == movedOnMarker -> Nothing
      _ -> Just e

pushIntoBodies0 :: QCtx -> Select -> IO (Select, [Name])
pushIntoBodies0 ctx sel = case selWhere sel of
  Nothing -> pure (sel, [])
  Just w -> do
    let items = fromItems (selFrom sel)
        nullable = nullableItems (selFrom sel)
    -- every FROM relation's label and output names (unknown names block unqualified matches)
    infos <- forM items $ \f -> do
      names <- outputNamesOf f
      pure (f, labelOf f, names)
    let cs = conjuncts w
    (moved, kept) <- foldM (\(mv, kp) c -> do
        -- a cast over a column needs the owning derived body's column types (planned on demand)
        target <- case pushTarget infos nullable c of
          Just t -> pure (Just t)
          Nothing | hasColumnCast c -> do
            types <- fmap concat . forM items $ \f -> case f of
              FDerived st _ cols _ -> (do
                  cs' <- bodyColumns st
                  let ns = cols ++ drop (length cols) (map fst cs')
                  pure (zip ns (map snd cs'))) `catch` \(_ :: SqlError) -> pure []
              _ -> pure []
            let target' = pushTargetWith (`lookup` types) infos nullable c
                -- a cast that does not preserve equality (1.5 and 1.50 render apart) stays above a
                -- deduplicating body, which keeps only one of the equal rows
                preserving = and [ any (\(fm, t, _, _, pe) -> pe && fm == kindId (tKind from) && t == kindId (tKind to)) castFacts
                                 | Cast (ColName ps) tn <- castsIn c, Just from <- [lookup (last ps) types], Right to <- [namedType (tnName tn)] ]
            pure $ case target' of
              Just (FDerived st _ _ _, _) | not preserving && dedups st -> Nothing
              other -> other
          Nothing -> pure Nothing
        -- a set operation whose arms disagree on a column's collation hands that column on with
        -- none: a conjunct compares it differently inside an arm, so it stays above (collation.md §1)
        target2 <- case target of
          Just (FDerived st _ _ _, _) | isSetBody st -> do
            conflicted <- (any cConflict . plColls <$> planStatement ctx {qcOuter = Nothing} st) `catch` \(_ :: SqlError) -> pure False
            pure (if conflicted then Nothing else target)
          _ -> pure target
        case target2 of
          Just (f, mapping) -> pure (mv ++ [(f, c, mapping)], kp)
          Nothing -> pure (mv, kp ++ [c])) ([], []) cs
    if null moved
      then pure (sel, [])
      else fmap (\x -> (x, [l | (FDerived _ (Just l) _ _, _, _) <- moved])) $ do
        -- a set-operation body's unified and per-leaf-arm column types: a pushed reference reads a
        -- widened arm column through the set operation's own conversion (planner.md §3.6)
        widenings <- forM [f | (f, _, _) <- moved] $ \f -> case f of
          FDerived st (Just l) _ _ | isSetBody st -> do
            w <- (do
                    outP <- planStatement ctx {qcOuter = Nothing} st
                    arms <- mapM (\a -> plTypes <$> planStatement ctx {qcOuter = Nothing} a) (leafArms st)
                    pure (Just (plTypes outP, arms))) `catch` \(_ :: SqlError) -> pure Nothing
            pure (l, w)
          FDerived _ (Just l) _ _ -> pure (l, Nothing)
          _ -> pure ("", Nothing)
        let rewriteFrom f = case f of
              FDerived st alias cols lat ->
                let mine = [(c, mp) | (f', c, mp) <- moved, sameItem f' f]
                    widen = maybe Nothing (\l -> join (lookup l widenings)) alias
                 in FDerived (foldl (\b (c, mp) -> fst (pushInto widen b c mp 0)) st mine) alias cols lat
              FJoin l r k on u n -> FJoin (rewriteFrom l) (rewriteFrom r) k on u n
              FGrouped inner a cl -> FGrouped (rewriteFrom inner) a cl
              other -> other
        pure sel {selFrom = map rewriteFrom (selFrom sel), selWhere = if null kept then Nothing else Just (foldl1 (Binary "and") kept)}
  where
    fromItems = concatMap leaves
    leaves f = case f of
      FJoin l r _ _ _ _ -> leaves l ++ leaves r
      FGrouped inner _ _ -> leaves inner
      other -> [other]
    nullableItems fs = concatMap (nullIn False) fs
    nullIn under f = case f of
      FJoin l r k _ _ _ ->
        nullIn (under || k `elem` ["right", "full"]) l ++ nullIn (under || k `elem` ["left", "full"]) r
      FGrouped inner _ _ -> nullIn under inner
      other -> [labelOf other | under]
    labelOf f = case f of
      FTable qn alias _ -> Just (fromMaybe (last qn) alias)
      FDerived _ alias _ _ -> alias
      FFunction fc alias _ _ _ -> Just (fromMaybe (fName fc) alias)
      _ -> Nothing
    sameItem a b = case (a, b) of
      (FDerived _ x _ _, FDerived _ y _ _) -> x == y
      _ -> False
    outputNamesOf f = case f of
      FTable qn _ cols -> case lookupTable (qcSnapshot ctx) (last qn) of
        Just t -> pure (Just (cols ++ drop (length cols) (map colName (tblColumns t))))
        Nothing -> case M.lookup (last qn) (qcCtes ctx) of
          Just d -> pure (Just (cols ++ drop (length cols) (cdNames d)))
          Nothing -> case M.lookup (last qn) (snViews (qcSnapshot ctx)) of
            Just v -> pure (Just (cols ++ drop (length cols) (map vcName (viewColumns v))))
            Nothing -> pure Nothing
      FDerived st _ cols _ -> pure (fmap (\ns -> cols ++ drop (length cols) ns) (syntaxOutputs st))
      _ -> pure Nothing
    bodyOutputs st = map fst <$> bodyColumns st
    -- the body's output names with, per column, its pushable source expression per SELECT arm
    bodyColumns st = do
      p <- planStatement ctx {qcOuter = Nothing} st
      pure (zip (plNames p) (plTypes p))
    pushTarget infos nullable c = pushTargetWith (const Nothing) infos nullable c
    pushTargetWith colType infos nullable c
      | not (safeConjunctWith colType c) = Nothing
      | otherwise =
          let refs = columnRefs c
              owners = [owner infos ref | ref <- refs]
           in case owners of
                [] -> Nothing
                (Just (f, lab) : _)
                  | all (== Just (f, lab)) (map (fmap (\(x, y) -> (x, y))) owners) && isDerived f && lab `notElem` nullable ->
                      fmap (\mp -> (f, mp)) (pushableMapping f [nm | (_, nm) <- refs])
                _ -> Nothing
    isDerived f = case f of
      -- Only body pushdown is legal for correlated LATERAL. Plan the
      -- rewritten syntax below the original dependency fence.
      FDerived {} -> True
      _ -> False
    owner infos (q, nm) = case q of
      Just qual -> case [(f, l) | (f, Just l, _) <- infos, l == qual] of
        [(f, l)] -> Just (f, Just l)
        _ -> Nothing
      Nothing -> case [(f, l) | (f, l, Just ns) <- infos, nm `elem` ns] of
        [(f, l)] | all (\(_, _, ns) -> maybe False (const True) ns) infos -> Just (f, l)
        _ -> Nothing
    -- output names referenced → the body's bare source column per arm
    pushableMapping f names = case f of
      FDerived st _ cols _ -> do
        let outNames = cols
        arms <- armMappings st
        let resolveName nm = case lookup nm (zip (renamedOutputs st outNames) [0 :: Int ..]) of
              Just j -> Just j
              Nothing -> Nothing
        js <- mapM resolveName names
        mapM_ (\j -> mapM_ (\arm -> if j < length arm && isJust (arm !! j) then Just () else Nothing) arms) js
        Just (zip names js)
      _ -> Nothing
    renamedOutputs st cols = cols ++ drop (length cols) (fromMaybe [] (syntaxOutputs st))
    -- per SELECT arm, per output column, the bare pushable source (Nothing blocks the column)
    armMappings st = case st of
      SSelect s
        | bodyPushable s, Just its <- expandBodyStars s -> Just [map (pushableItem s) its]
        | otherwise -> Nothing
      SSetOp a b _ _ -> (++) <$> armMappings a <*> armMappings b
      -- an ORDER BY without LIMIT / OFFSET over a set operation does not block it
      SQueryTail i _ Nothing Nothing -> armMappings i
      _ -> Nothing
    bodyPushable s =
      isNothing (selLimit s) && isNothing (selOffset s)
        && groupingOk s
    isStar e = case e of
      Star _ -> True
      _ -> False
    groupingOk s
      | null (selGroup s) = null (concatMap (collectAggregates . itemExpr) (selItems s)) && isNothing (selHaving s) && not (selHasGroup s)
      | otherwise = all plainKey (selGroup s)
    plainKey g = case g of
      Call f -> take 1 (fName f) /= "$"
      _ -> True
    -- a body's `*` expands to its FROM items' columns, each a bare qualified column
    expandBodyStars s = fmap concat . forM' (selItems s) $ \it -> case itemExpr it of
      Star [] -> concat <$> mapM starOf (leavesB (selFrom s))
      Star q -> concat <$> mapM starOf [f | f <- leavesB (selFrom s), labelOf f == Just (last q)]
      _ -> Just [it]
    forM' xs g = mapM g xs
    leavesB = concatMap leaves
    starOf f = case (labelOf f, outputNamesPure f) of
      (Just l, Just ns) -> Just [Item (ColName [l, n]) Nothing | n <- ns]
      _ -> Nothing
    outputNamesPure f = case f of
      FTable [n] _ cols | Just d <- M.lookup n (qcCtes ctx) -> Just (cols ++ drop (length cols) (cdNames d))
      FTable qn _ cols -> case lookupTable (qcSnapshot ctx) (last qn) of
        Just t -> Just (cols ++ drop (length cols) (map colName (tblColumns t)))
        Nothing -> Nothing
      FDerived st _ cols _ -> fmap (\ns -> cols ++ drop (length cols) ns) (syntaxOutputs st)
      _ -> Nothing
    syntaxOutputs st = case st of
      SSelect s -> fmap (map (\it -> fromMaybe (outputName (itemExpr it)) (itemAlias it))) (expandBodyStars s)
      SSetOp a _ _ _ -> syntaxOutputs a
      SQueryTail i _ _ _ -> syntaxOutputs i
      _ -> Nothing
    pushableItem s it = case itemExpr it of
      e@(ColName _)
        | not (null (selGroup s)) && e `notElem` selGroup s && not (pkDependent s e) -> Nothing
        | not (windowsPartitionBy s e) -> Nothing
        -- a DISTINCT ON body pushes only into a bare ON key's column (planner.md §3.2)
        | not (null (selDistinctOn s)) && not (any (onKeyMatches s it) (selDistinctOn s)) -> Nothing
        | otherwise -> Just e
      _ -> Nothing
    onKeyMatches s it k = case (k, itemExpr it) of
      (ColName a, ColName b) | a == b -> True
      (ColName [a], ColName b) | a == last b && (maybe True (== a) (itemAlias it)) -> True
      (ColName [a], _) | itemAlias it == Just a -> True
      (Lit LInteger n, _) | Just pos <- lookup it (zip (selItems s) [1 :: Int ..]) -> show pos == n
      _ -> False
    -- a column of a table whose whole primary key is grouped is a grouping column too (functional
    -- dependency, grammar.md §11)
    pkDependent s e = case (selFrom s, e) of
      ([FTable qn alias _], ColName ps) | Just t <- lookupTable (qcSnapshot ctx) (last qn), not (null (tblPrimaryKey t)) ->
        let label = fromMaybe (last qn) alias
            grouped = [n | ColName gs <- selGroup s, let n = last gs, length gs == 1 || init gs == [label]]
            pkNames = [colName (tblColumns t !! o) | o <- tblPrimaryKey t]
         in (length ps == 1 || init ps == [label]) && all (`elem` grouped) pkNames && last ps `elem` map colName (tblColumns t)
      _ -> False
    windowsPartitionBy s e =
      let calls = concatMap (collectWindowCalls . itemExpr) (selItems s)
          specOf c = case c of
            WindowCall _ (Just sp) _ -> Just sp
            WindowCall _ Nothing (Just n) -> lookup n (selWindows s)
            _ -> Nothing
       in all (\c -> maybe False (\sp -> e `elem` wsPartition sp) (specOf c)) calls
    isSetBody st = case st of
      SSetOp {} -> True
      SQueryTail i _ Nothing Nothing -> isSetBody i
      _ -> False
    leafArms st = case st of
      SSetOp a b _ _ -> leafArms a ++ leafArms b
      SQueryTail i _ Nothing Nothing -> leafArms i
      other -> [other]
    -- push into each leaf arm (numbered left to right), returning the next arm number
    pushInto widen st c mapping k = case st of
      SSelect s -> (SSelect s {selWhere = Just (maybe (substitute' s c) (\w -> Binary "and" w (substitute' s c)) (selWhere s))}, k + 1)
      SSetOp a b kind al ->
        let (a', k1) = pushInto widen a c mapping k
            (b', k2) = pushInto widen b c mapping k1
         in (SSetOp a' b' kind al, k2)
      SQueryTail i o Nothing Nothing ->
        let (i', k1) = pushInto widen i c mapping k
         in (SQueryTail i' o Nothing Nothing, k1)
      other -> (other, k + 1)
      where
        substitute' s e =
          let its = fromMaybe (selItems s) (expandBodyStars s)
           in keepLiteralWidth (replaceCols (\(_, nm) -> case lookup nm mapping of
                Just j | j < length its -> Just (widened j (itemExpr (its !! j)))
                _ -> Nothing) e)
        -- under a wider integer output an arm takes the conjunct as written: its integer literals
        -- keep the output's width (a value beyond the arm's own range finds nothing, planner.md §3.6)
        keepLiteralWidth e = case widen of
          Just (outs, arms)
            | k < length arms
            , (ot : _) <- [o | (_, j) <- mapping, j < length outs, j < length (arms !! k), let o = outs !! j, let at = arms !! k !! j, isInteger at, isInteger o, at /= o] ->
                mapLiterals ot e
          _ -> e
        mapLiterals ot e = case e of
          Lit LInteger _ -> Cast e (TypeName (typeName ot) (-1) (-1) 0 0 [])
          Unary "-" (Lit LInteger _) -> Cast e (TypeName (typeName ot) (-1) (-1) 0 0 [])
          Binary op a b -> Binary op (mapLiterals ot a) (mapLiterals ot b)
          Unary op a -> Unary op (mapLiterals ot a)
          Paren a -> Paren (mapLiterals ot a)
          _ -> e
        -- an integer arm column under a decimal output reads CAST(col AS decimal); an f32 one under
        -- an f64 output CAST(col AS f64); every other unification is the bare column
        widened j e = case widen of
          Just (outs, arms)
            | k < length arms, j < length (arms !! k), j < length outs ->
                let at = arms !! k !! j
                    ot = outs !! j
                 in if (isInteger at && tKind ot == KDecimal) || (tKind at == KF32 && tKind ot == KF64)
                      then Cast e (TypeName (typeName (withoutModifiers ot)) (-1) (-1) 0 0 [])
                      else e
          _ -> e

-- | A conjunct the safe gate admits (planner.md §3.5): AND/OR/NOT over comparisons, null tests,
-- IS [NOT] DISTINCT FROM and LIKE with a literal pattern, over bare columns, literals, parameters and
-- literal casts.
safeConjunct :: Expr -> Bool
safeConjunct = safeConjunctWith (const Nothing)

-- | The gate with the conjunct's column types known: a cast over a column is admitted when the
-- catalog classifies the pair traps = false (functions.md §15; an identity cast has no row).
safeConjunctWith :: (Name -> Maybe SqlType) -> Expr -> Bool
safeConjunctWith colType e = case e of
  Paren x -> safeConjunctWith colType x
  Binary op a b
    | op `elem` ["and", "or"] -> safeConjunctWith colType a && safeConjunctWith colType b
    | op `elem` ["=", "<>", "!=", "<", "<=", ">", ">=", "is distinct from", "is not distinct from"] -> value a && value b && hasCol
    | op `elem` ["like", "not like", "ilike", "not ilike"] -> value a && literalPattern b && hasCol
  -- an IN list over values is the OR chain of its comparisons
  In x vs Nothing _ -> value x && all value vs && hasCol
  Unary op x
    | op == "not" -> safeConjunctWith colType x
    | op `elem` ["is null", "is not null", "is true", "is false", "is not true", "is not false", "is unknown", "is not unknown"] -> value x
  ColName _ -> True
  _ -> False
  where
    hasCol = not (null (columnRefs e))
    value x = case x of
      ColName _ -> True
      Lit _ _ -> True
      Param _ -> True
      Paren y -> value y
      Cast (Lit _ _) _ -> True
      Cast (ColName ps) tn
        | tnDims tn == 0, Just from <- colType (last ps), Right to <- namedType (tnName tn) ->
            any (\(f, t, _, traps, _) -> not traps && f == kindId (tKind from) && t == kindId (tKind to)) castFacts
      -- a built-in function classified traps = false over safe values (planner.md §3.5)
      Call f | fName f `elem` nonTrappingFunctions, not (fStar f), null (fOrder f), isNothing (fFilter f), not (fDistinct f) -> all value (fArgs f)
      _ -> False
    literalPattern x = case x of
      Lit LString t -> take 1 (reverse t) /= "\\"
      _ -> False

-- | The column casts in a conjunct.
castsIn :: Expr -> [Expr]
castsIn e = case e of
  c@(Cast (ColName _) _) -> [c]
  Subquery _ -> []
  Exists _ -> []
  _ -> concatMap castsIn (children e)

-- | Whether a body deduplicates rows (DISTINCT, grouping, a distinct set operation).
dedups :: Statement -> Bool
dedups st = case st of
  SSelect s -> selDistinct s || not (null (selGroup s)) || selHasGroup s
  SSetOp a b _ al -> not al || dedups a || dedups b
  SQueryTail i _ _ _ -> dedups i
  _ -> False

-- | Whether a conjunct casts a column (the typed safe gate's case).
hasColumnCast :: Expr -> Bool
hasColumnCast e = case e of
  Cast (ColName _) _ -> True
  Subquery _ -> False
  Exists _ -> False
  _ -> any hasColumnCast (children e)

-- | (qualifier, name) of every column reference in an expression syntax.
columnRefs :: Expr -> [(Maybe Name, Name)]
columnRefs e = case e of
  ColName [n] -> [(Nothing, n)]
  ColName ps | length ps >= 2 -> [(Just (last (init ps)), last ps)]
  Subquery _ -> [(Just "$subquery", "$")]
  Exists _ -> [(Just "$subquery", "$")]
  _ -> concatMap columnRefs (children e)

-- | Replace column references by the given syntax.
replaceCols :: ((Maybe Name, Name) -> Maybe Expr) -> Expr -> Expr
replaceCols f e = case e of
  ColName [n] -> fromMaybe e (f (Nothing, n))
  ColName ps | length ps >= 2 -> fromMaybe e (f (Just (last (init ps)), last ps))
  Binary op a b -> Binary op (replaceCols f a) (replaceCols f b)
  Unary op x -> Unary op (replaceCols f x)
  Paren x -> Paren (replaceCols f x)
  Cast x t -> Cast (replaceCols f x) t
  Call fc -> Call fc {fArgs = map (replaceCols f) (fArgs fc)}
  In x vs Nothing neg -> In (replaceCols f x) (map (replaceCols f) vs) Nothing neg
  _ -> e

catchSql :: IO a -> (SqlError -> IO a) -> IO a
catchSql = catch

-- | A single derived / view / CTE FROM item shows its body under its own node (explain.md §5).
wrapSingle :: QCtx -> [From] -> ENode -> ENode
wrapSingle ctx fs body = case fs of
  [FDerived _ (Just a) _ _] | Just cn <- lookup a (qcInlined ctx) -> ENode ("CTE Scan " ++ cn) "-" (enEst body) [body]
  [FDerived _ alias _ _] -> ENode (maybe "Subquery" ("Subquery " ++) alias) "-" (enEst body) [body]
  [FTable qn alias _]
    | length qn == 1 && M.member (last qn) (qcCtes ctx) -> ENode ("CTE Scan " ++ last qn) "-" (enEst body) []
    | M.member (last qn) (snViews (qcSnapshot ctx)) -> ENode ("Subquery " ++ fromMaybe (last qn) alias) "-" (enEst body) [body]
  _ -> body

-- Record-returning json functions (json-table.md §2) ---------------------------------------------

-- | json[b]_to_record(set) over a column-definition list, json[b]_populate_record(set) over the
-- composite type of a base value: members map to columns by name, coerced like JSON_VALUE; a JSON
-- null member is NULL; a missing member is NULL (to_*) or the base field (populate_*).
recordSrf :: Resolver -> String -> [ColumnDef] -> [Expression] -> IO ([(Name, SqlType)], Bool, Meter -> [Value] -> ([Value] -> IO Bool) -> IO ())
recordSrf r fname defs args = do
  let populate = "populate" `elem` [take 8 (drop 5 fname), take 8 (drop 6 fname)]
      setOf = "set" == reverse (take 3 (reverse fname))
      jsonb = take 5 fname == "jsonb"
      docType = if jsonb then tJsonb else tJson
  when (length args /= (if populate then 2 else 1)) $ throwIO (undefinedFunction ("function " ++ fname ++ " does not exist"))
  let doc = last args
  unless (tKind (exType doc) `elem` [tKind docType, KUnknown]) $
    throwIO (undefinedFunction ("function " ++ fname ++ "(" ++ intercalate ", " (map (typeName . exType) args) ++ ") does not exist"))
  cols <-
    if populate
      then do
        let bt = exType (head args)
        case tKind bt of
          KComposite -> pure [(fieldName fl, fieldType fl) | fl <- tFields bt]
          KRecord -> throwIO (featureNotSupported "a populate_record base of an anonymous record type is not supported")
          _ -> throwIO (sqlError "42804" ("first argument of " ++ fname ++ " must be a row type"))
      else do
        cs <- forM defs $ \d -> do
          t <- resolveType r (cdType d)
          when (tKind t `elem` [KComposite, KArray] || tnDims (cdType d) > 0) $ throwIO (featureNotSupported "a composite/array record column is not supported yet")
          pure (cdName d, t)
        let names = map fst cs
        forM_ (zip [0 :: Int ..] names) $ \(i, n) -> when (n `elem` take i names) $ throwIO (sqlError "42701" ("column \"" ++ n ++ "\" specified more than once"))
        pure cs
  let width = length cols
      fnLabel = fname
      members j = case j of
        JObject ms -> Just ms
        _ -> Nothing
      rowFor m base j = case members j of
        Nothing -> throwIO (sqlError "22023" ("cannot call " ++ fnLabel ++ " on a non-object"))
        Just ms -> forM (zip [0 :: Int ..] cols) $ \(i, (n, t)) ->
          -- a json document keeps duplicate keys; the last one wins
          case lookup n (reverse ms) of
            Nothing -> pure (if populate then base !! i else nullOf t)
            Just JNull -> pure (nullOf t)
            Just item -> coerceJsonItem m item t
      -- a json document's member converts from its source text (json-table.md §2)
      rawItem m raw t = case raw of
        RScal JNull _ -> pure (nullOf t)
        RScal (JString str) _ -> case tKind t of
          KJson -> pure (Value t (DJson (renderJson (JString str))))
          KJsonb -> pure (Value t (DJsonb (JString str)))
          _ -> coerceJsonItem m (JString str) t
        _ -> case tKind t of
          KJson -> pure (Value t (DJson (rawText raw)))
          KJsonb -> castValue (Just m) (vText (rawText raw)) t
          KComposite -> throwIO (featureNotSupported "a composite/array record column is not supported yet")
          KArray -> throwIO (featureNotSupported "a composite/array record column is not supported yet")
          _ -> unmetered m (literalValue (Just m) (rawText raw) t)
      rawRowFor m base raw = case raw of
        RObj ms _ -> forM (zip [0 :: Int ..] cols) $ \(i, (n, t)) -> case lookup n (reverse ms) of
          Nothing -> pure (if populate then base !! i else nullOf t)
          Just item -> rawItem m item t
        _ -> throwIO (sqlError "22023" ("cannot call " ++ fnLabel ++ " on a non-object"))
      parsed m v = case vDatum v of
        DJsonb j -> pure j
        DJson t -> do
          -- a root container of the wrong kind raises first; the set form de-escapes element by
          -- element, below (json.md §4.2)
          case jsonRoot t of
            Just '[' | not setOf -> throwIO (sqlError "22023" ("cannot call " ++ fnLabel ++ " on a non-object"))
            Just '{' | setOf -> throwIO (sqlError "22023" ("cannot call " ++ fnLabel ++ " on a non-array"))
            Just '[' -> pure JNull
            _ -> either throwIO pure (parseJson True t)
        _ -> pure JNull
      emitRow m sink row = do
        guard m
        chargeN m costGeneratedRow
        sink row
      gen m vals sink = do
        let baseV = if populate then head vals else nullOf tUnknown
            base = if populate && not (isNull baseV) then rowOf baseV else [nullOf t | (_, t) <- cols]
            dv = last vals
        if isNull dv
          then unless setOf (() <$ emitRow m sink base)
          else do
            j <- parsed m dv
            let jsonArrayText = case vDatum dv of
                  DJson t | jsonRoot t == Just '[' -> Just t
                  _ -> Nothing
            if setOf && isJust jsonArrayText
              then case jsonArrayText >>= rawParse of
                Just (RArr xs _) ->
                  let go [] = pure ()
                      go (x : rest) = do
                        _ <- case x of
                          RArr _ _ -> throwIO (sqlError "22023" ("cannot call " ++ fnLabel ++ " on a non-object"))
                          _ -> either throwIO pure (parseJson True (rawText x))
                        row <- rawRowFor m base x
                        c <- emitRow m sink row
                        when c (go rest)
                   in go xs
                _ -> throwIO (invalidText "invalid input syntax for type json")
              else if setOf
              then case j of
                JArray xs ->
                  let go [] = pure ()
                      go (x : rest) = do
                        row <- rowFor m base x
                        c <- emitRow m sink row
                        when c (go rest)
                   in go xs
                _ -> throwIO (sqlError "22023" ("cannot call " ++ fnLabel ++ " on a non-array"))
              else do
                row <- case vDatum dv of
                  DJson t | Just raw <- rawParse t -> rawRowFor m base raw
                  _ -> rowFor m base j
                () <$ emitRow m sink row
  _ <- pure width
  pure (cols, True, gen)

-- | A FROM item that is, or holds inside a parenthesized join, a LATERAL derived table.
hasLateral :: From -> Bool
hasLateral f = case f of
  FDerived _ _ _ lat -> lat
  FGrouped inner _ _ -> hasLateral inner
  FJoin l r _ _ _ _ -> hasLateral l || hasLateral r
  _ -> False

-- | A join holding an implicitly lateral source (an SRF or JSON_TABLE) on a non-leading side.
implicitLateral :: From -> Bool
implicitLateral f = case f of
  FGrouped inner _ _ -> implicitLateral inner
  FJoin l r _ _ _ _ -> implicitLateral l || isImplicit l || isImplicit r || implicitLateral r
  _ -> False
  where
    isImplicit x = case x of
      FFunction {} -> True
      FJsonTable _ -> True
      _ -> False

-- | Grouping state (first-appearance order): groups indexed by their canonical key bytes, with a
-- linear fallback for key values the key encoding cannot represent.
data Groups = Groups
  { gtIndex :: M.Map B.ByteString Int
  , gtFallback :: [([Value], Int)]
  , gtRows :: IM.IntMap ([Value], [AggState])
  }

emptyGroups :: Groups
emptyGroups = Groups M.empty [] IM.empty

-- | Equal under GROUP BY (valuesEqual, NULLs together) iff equal bytes; Nothing when unencodable.
groupKeyBytes :: [Value] -> Maybe B.ByteString
groupKeyBytes ks = B.concat <$> mapM enc ks
  where
    enc v
      | isNull v = Just (B.singleton 0)
      | otherwise = case encodeKey v of
          Right b -> Just (B.concat [B.singleton 1, word32 (B.length b), b])
          Left _ -> Nothing
    word32 n = B.pack [fromIntegral (n `div` 16777216), fromIntegral (n `div` 65536 `mod` 256), fromIntegral (n `div` 256 `mod` 256), fromIntegral (n `mod` 256)]

groupLookup :: Groups -> [Value] -> Maybe Int
groupLookup gt ks = case groupKeyBytes ks of
  Just b -> M.lookup b (gtIndex gt)
  Nothing -> lookup True [(rowEqNulls k ks, i) | (k, i) <- gtFallback gt]
  where
    rowEqNulls a b = length a == length b && and (zipWith (\x y -> (isNull x && isNull y) || (not (isNull x) && not (isNull y) && valuesEqual x y)) a b)

groupStore :: Groups -> Maybe Int -> [Value] -> [AggState] -> Groups
groupStore gt found ks st = case found of
  Just i -> gt {gtRows = IM.adjust (\(k0, _) -> (k0, st)) i (gtRows gt)}
  Nothing ->
    let i = IM.size (gtRows gt)
     in case groupKeyBytes ks of
          Just b -> gt {gtIndex = M.insert b i (gtIndex gt), gtRows = IM.insert i (ks, st) (gtRows gt)}
          Nothing -> gt {gtFallback = gtFallback gt ++ [(ks, i)], gtRows = IM.insert i (ks, st) (gtRows gt)}

-- | A FULL JOIN with USING or NATURAL anywhere in the FROM tree (deferred, 0A000).
fullUsing :: From -> Bool
fullUsing f = case f of
  FJoin l r kind _ using natural -> (kind == "full" && (natural || not (null using))) || fullUsing l || fullUsing r
  FGrouped inner _ _ -> fullUsing inner
  _ -> False

-- | Rewrite each reference to an inlinable CTE into the equivalent derived table (planner.md §3.4),
-- so body pushdown reaches it. Only when every CTE name the body uses still means what it meant at
-- the definition.
inlineCtes :: QCtx -> Select -> Select
inlineCtes ctx sel = sel {selFrom = map go (selFrom sel)}
  where
    go f = case f of
      FTable [n] alias cols
        | Just d <- M.lookup n (qcCtes ctx)
        , Just (body, scope) <- cdInline d
        , all (sameScope scope body) (M.keys (qcCtes ctx)) ->
            FDerived body (Just (fromMaybe n alias)) (cols ++ drop (length cols) (cdNames d)) False
      FJoin l r k on u nat -> FJoin (go l) (go r) k on u nat
      FGrouped inner a c -> FGrouped (go inner) a c
      other -> other
    sameScope scope body name
      | refsInStatement name body == 0 = True
      | otherwise = case (lookup name scope, M.lookup name (qcCtes ctx)) of
          (Just a, Just d) -> a == cdRows d
          _ -> False

selectLike :: Statement -> Bool
selectLike st = case st of
  SSelect _ -> True
  SSetOp {} -> True
  _ -> False


-- EXPLAIN ANALYZE attribution (explain.md §3) -------------------------------------------------------

-- | One SELECT pipeline's stage probes. The rendered top node takes the root probe (output
-- projection and row_produced); a stage without a rendered node charges the root.
data PipelineProbes = PipelineProbes
  { prTop :: Probe
  , prFilter :: Probe
  , prAggregate :: Probe
  , prWindow :: Probe
  , prDistinct :: Probe
  , prSort :: Probe
  , prFrom :: Probe
  }

newPipelineProbes :: IO PipelineProbes
newPipelineProbes = PipelineProbes <$> newProbe <*> newProbe <*> newProbe <*> newProbe <*> newProbe <*> newProbe <*> newProbe

-- | Attach a pipeline's probes to its rendered nodes: the top node gets the root probe, each
-- pipeline node its stage's, and the FROM root the source probe. A stage whose node is absent
-- charges its nearest rendered ancestor (the pipeline nodes sum into the top at render).
attachProbes :: PipelineProbes -> ENode -> ENode
attachProbes pr n0 =
  let (n1, used) = go True n0
      stages = [prTop pr, prFilter pr, prAggregate pr, prWindow pr, prDistinct pr, prSort pr, prFrom pr]
      orphans = [p | p <- stages, p `notElem` used]
   in n1 {enExtra = enExtra n1 ++ orphans}
  where
    stage l = case l of
      "Filter" -> Just (prFilter pr)
      "Aggregate" -> Just (prAggregate pr)
      "Window" -> Just (prWindow pr)
      "Distinct" -> Just (prDistinct pr)
      "Sort" -> Just (prSort pr)
      "Limit" -> Just (prTop pr)
      _ -> Nothing
    go top n = case (stage (enLabel n), enKids n) of
      (Just p, [k]) ->
        let (k', used) = go False k
            mine = if top then prTop pr else p
         in (n {enProbe = Just mine, enKids = [k']}, mine : used)
      _ -> case enProbe n of
        Just _ -> (n, [])
        Nothing -> (n {enProbe = Just (prFrom pr)}, [prFrom pr])

-- Query memory: aggregate state (memory.md §6.3) and the lane's safe-to-discard allowlist ---------

-- | What one fold retains beyond its group's entry (memory.md §6.3).
retainedBytes :: AggSpec -> Value -> Maybe Value -> Int64
retainedBytes spec v extra = case agName spec of
  n
    | n `elem` ["json_agg", "jsonb_agg"] -> valueBytes v
    | n `elem` ["json_agg_strict", "jsonb_agg_strict"] -> if isNull v then 0 else valueBytes v
    | n `elem` jsonAggregates -> keyBytes [v, fromMaybe (nullOf tUnknown) extra]
  "array_agg" -> valueBytes v
  "string_agg" -> if isNull v then 0 else keyBytes [v, fromMaybe (nullOf tText) extra]
  _ -> 0

-- | An in-aggregate ORDER BY tuple's keys as retained: a collated text key as its sort key.
retainedKeys :: Meter -> AggSpec -> [Value] -> IO [Value]
retainedKeys m spec ks = forM (zip (map fst (agOrder spec)) ks) $ \(e, k) -> do
  c <- keyCollation m e
  case c of
    Just cc | not (isNull k) -> decorateKey cc k
    _ -> pure k

sqlFalse :: SqlError -> IO Bool
sqlFalse _ = pure False

-- | Whether evaluating an expression leaves nothing behind, so a lane attempt that evaluated it can
-- be discarded and the row path run instead (cost.md §6.1 "Eligibility").
discardSafe :: Expression -> Bool
discardSafe e
  | isJust (exFolded e) = scalarType (exType e)
  | otherwise = case exNode e of
      NConst -> scalarType (exType e)
      NColumn _ -> True
      NParam _ _ -> True
      NAdmitted l xs -> l `elem` safeAdmitted && scalarType (exType e) && all discardSafe xs
      NAnd x y -> discardSafe x && discardSafe y
      NOr x y -> discardSafe x && discardSafe y
      NCompare _ x y -> discardSafe x && discardSafe y
      NIn x cs -> discardSafe x && all discardSafe cs
      -- a folded membership list is safe unless it could be the subject's key point source (an
      -- exact-type or integer-promoted list carries that bookkeeping)
      NInSub _ x arr -> discardSafe x && case tElement (exType arr) of
        Just et -> not (samePointType et (exType x))
        Nothing -> False
      -- an uncorrelated scalar or EXISTS subquery is an initplan: the lane sees only its value; a
      -- folded membership list is safe unless it could be the subject's key point source
      NSub False _ [] -> scalarType (exType e)
      NSub False _ [x, mk] | NConst <- exNode mk -> discardSafe x && not (samePointType (exType mk) (exType x))
      NSub {} -> False
      NNotInSub _ x mk -> discardSafe x && not (samePointType (exType mk) (exType x))
      NChain xs -> all discardSafe xs
      NCall f xs ->
        f `notElem` unsafeCalls
          && (f `elem` ["like", "not like", "ilike", "not ilike"] || all (\c -> c == '_' || c `elem` ['a' .. 'z'] || c `elem` ['0' .. '9']) f)
          && not ("regexp" `isPrefixOf` f)
          && scalarType (exType e)
          && all (\x -> scalarType (exType x) && discardSafe x) xs
      _ -> False
  where
    safeAdmitted = ["cast", "neg", "not", "arith", "arith/", "arith%", "isnull", "isnotnull", "distinct", "notdistinct", "case", "coalesce", "greatest", "nullif", "like", "notlike"]
    unsafeCalls = ["uuidv4", "gen_random_uuid", "uuidv7", "clock_timestamp", "nextval", "currval", "setval", "lastval", "similar", "not similar", "substring", "regexp_replace", "regexp_match", "regexp_matches", "regexp_split_to_array", "regexp_split_to_table", "regexp_count", "regexp_instr", "regexp_like", "regexp_substr"]
    -- The key point families include both float widths (memory.md §5.4).
    samePointType et st =
      let numeric t = isInteger t || tKind t == KDecimal
          untyped t = tKind t == KUnknown
       in not (untyped et || untyped st) && (tKind et == tKind st || (numeric et && numeric st) || (isFloat et && isFloat st))
    scalarType t = tKind t `elem` [KBool, KI16, KI32, KI64, KF32, KF64, KText, KDecimal, KBytea, KUuid, KDate, KTimestamp, KTimestamptz, KTime, KInterval, KUnknown]

-- | The context a recursive CTE's reference is met in (recursive-cte.md §6, PostgreSQL's
-- RecursionContext).
data RecCtx = RcOk | RcNonRecursive | RcSubquery | RcOuterJoin | RcIntersect | RcExcept
  deriving (Eq)

-- | Walk a term in PostgreSQL's order, raising 42P19 at the first reference its context forbids.
walkRecursion :: Name -> IORef Bool -> RecCtx -> Statement -> IO ()
walkRecursion name seen = walkSt
  where
    bad what = throwIO (sqlError "42P19" ("recursive reference to query \"" ++ name ++ "\" must not appear " ++ what))
    ref c = case c of
      RcOk -> do
        already <- readIORef seen
        when already $ bad "more than once"
        writeIORef seen True
      RcNonRecursive -> bad "within its non-recursive term"
      RcSubquery -> bad "within a subquery"
      RcOuterJoin -> bad "within an outer join"
      RcIntersect -> bad "within INTERSECT"
      RcExcept -> bad "within EXCEPT"
    walkSt c st = case st of
      SSelect sel -> do
        mapM_ (walkEx c . itemExpr) (selItems sel)
        mapM_ (walkFrom c) (selFrom sel)
        mapM_ (walkEx c) (selWhere sel)
        mapM_ (walkEx c) (selGroup sel)
        mapM_ (walkEx c) (selHaving sel)
        mapM_ (walkEx c . oExpr) (selOrder sel)
      SValues rows _ _ _ -> mapM_ (walkEx c) (concat rows)
      SSetOp a b kind allFlag
        | c == RcOk -> case (kind, allFlag) of
            ("intersect", True) -> walkSt RcIntersect a >> walkSt RcIntersect b
            ("except", False) -> walkSt RcOk a >> walkSt RcExcept b
            ("except", True) -> walkSt RcExcept a >> walkSt RcExcept b
            _ -> walkSt RcOk a >> walkSt RcOk b
        | otherwise -> walkSt c a >> walkSt c b
      SQueryTail b ords l o -> walkSt c b >> mapM_ (walkEx c) (map oExpr ords ++ maybeToList l ++ maybeToList o)
      SWith _ ctes body
        | name `elem` map cteName ctes -> pure ()
        | otherwise -> mapM_ (walkSt c . cteBody) ctes >> walkSt c body
      _ -> pure ()
    walkFrom c f = case f of
      FTable [n] _ _ | n == name -> ref c
      FTable {} -> pure ()
      FJoin l r kind on _ _ -> do
        let outer side = if c == RcOk && side then RcOuterJoin else c
        walkFrom (outer (kind `elem` ["right", "full"])) l
        walkFrom (outer (kind `elem` ["left", "full"])) r
        mapM_ (walkEx c) on
      FDerived b _ _ _ -> walkSt c b
      FFunction fc _ _ _ _ -> mapM_ (walkEx c) (fArgs fc)
      FGrouped inner _ _ -> walkFrom c inner
      FJsonTable _ -> pure ()
    -- an expression reaches the CTE only through a sublink, always "within a subquery"
    walkEx c e = case e of
      Subquery b -> walkSt RcSubquery b
      Exists b -> walkSt RcSubquery b
      In x vs (Just b) _ -> walkEx c x >> mapM_ (walkEx c) vs >> walkSt RcSubquery b
      Quantified _ x _ a (Just b) -> walkEx c x >> mapM_ (walkEx c) a >> walkSt RcSubquery b
      ArrayCtor vs (Just b) -> mapM_ (walkEx c) vs >> walkSt RcSubquery b
      _ -> mapM_ (walkEx c) (children e)

-- | 42P19 for an aggregate (or grouping) at a query level whose FROM reads the reference directly;
-- a level that reads it only through a derived table may aggregate (§6).
recursionAggregates :: Name -> Statement -> IO ()
recursionAggregates name st = case st of
  SSelect sel -> do
    let direct = any directRef (selFrom sel)
        aggs = concatMap collectAggregates (map itemExpr (selItems sel) ++ maybeToList (selHaving sel))
    when (direct && not (null aggs && null (selGroup sel))) $
      throwIO (sqlError "42P19" "aggregate functions are not allowed in a recursive query's recursive term")
    forM_ (selFrom sel) derived
  SSetOp a b _ _ -> recursionAggregates name a >> recursionAggregates name b
  SQueryTail b _ _ _ -> recursionAggregates name b
  SWith _ ctes body | name `notElem` map cteName ctes -> mapM_ (recursionAggregates name . cteBody) ctes >> recursionAggregates name body
  _ -> pure ()
  where
    directRef f = case f of
      FTable [n] _ _ -> n == name
      FJoin l r _ _ _ _ -> directRef l || directRef r
      FGrouped inner _ _ -> directRef inner
      _ -> False
    derived f = case f of
      FDerived b _ _ _ -> recursionAggregates name b
      FJoin l r _ _ _ _ -> derived l >> derived r
      FGrouped inner _ _ -> derived inner
      _ -> pure ()
