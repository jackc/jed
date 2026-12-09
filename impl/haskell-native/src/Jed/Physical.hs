-- | Physical selection for a one-base-relation SELECT (planner.md §4 rules 1, 4, 5, 8;
-- estimator.md §9.1): compose every access candidate with the order it naturally provides, add the
-- order-only B-tree walks a LIMIT admits, estimate each complete pipeline through LIMIT/OFFSET and
-- take the cheapest (ties keep canonical access order). The same estimate renders EXPLAIN.
module Jed.Physical
  ( OrderChoice (..)
  , Phys (..)
  , AggShape (..)
  , Shape (..)
  , OrderKey
  , choosePhys
  , estimatePipeline
  , physSource
  , physStart
  , orderElided
  , physStreaming
  , whereContradiction
  , resolveIndexPredicates
  , resolveIndexPredicatesAt
  , topK
  , topKFor
  , pipelineAbove
  , pkOrder
  , scanNodeFor
  ) where

import Control.Exception (catch)
import Control.Monad (forM)
import qualified Data.ByteString as B
import Data.Int (Int64)
import Data.List (intercalate, sortBy)
import Jed.Verbose (andChainSpell, filterSpell, spell)
import Data.Maybe (fromMaybe, isJust, isNothing)
import Data.Ord (comparing)
import Jed.Access
import Jed.Ast (Expr (..), Name)
import Jed.Catalog
import Jed.Encoding (fixedWidth)
import Jed.Error (SqlError)
import Jed.Estimate
import Jed.Expr hiding (cName)
import Jed.Gen.Costs
import Jed.Meter
import Jed.Resolve (newResolver, resolve)
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Tree
import Jed.Types
import Jed.Utf8 (encode)
import Jed.Value

data OrderChoice = OrdNone | OrdPk Bool | OrdIndex Index Bool -- ^ the index, walked backward (indexes.md §11.1)

data Phys = Phys
  { phTable :: Table
  , phPreds :: [(Index, Maybe Expression)]
  , phCand :: Candidate
  , phOrder :: OrderChoice
  }

data AggShape = AggShape {agGroups :: [Expression], agArgs :: [Expression], agCount :: Int, agHaving :: Maybe Expression, agSets :: Int}

-- | The logical facts the pipeline estimate needs (Go estimateSelectPlan's inputs).
data Shape = Shape
  { shWhere :: Maybe Expression
  , shAgg :: Maybe AggShape
  , shDistinct :: Bool
  , shOrderCount :: Int
  , shOrderExprs :: [Expression] -- ^ computed (non-column) ORDER BY keys, evaluated pre-sort
  , shLimit :: Maybe Int64
  , shOffset :: Maybe Int64
  , shProj :: [Expression]
  , shTouched :: Int
  , shWindow :: Maybe ([Expression], Int) -- ^ window keys and arguments, function count
  , shDistinctOn :: Maybe [Expression] -- ^ a DISTINCT ON query's dedup keys (grammar.md §11.1)
  }

-- | A bare-column ORDER BY key: (column ordinal, descending, effective NULLS FIRST).
type OrderKey = (Int, Bool, Bool)

-- | Partial-index predicates resolved over the table's own columns.
resolveIndexPredicates :: Hooks -> Table -> IO [(Index, Maybe Expression)]
resolveIndexPredicates = resolveIndexPredicatesAt 0

-- | Partial-index predicates over the table's columns placed at a slot offset.
resolveIndexPredicatesAt :: Int -> Hooks -> Table -> IO [(Index, Maybe Expression)]
resolveIndexPredicatesAt off hooks t = forM (tblIndexes t) $ \ix0 -> do
  frame <- newFrame
  let pad = [(binding ["$pad"] ("$" ++ show i) tUnknown) {bQualifiedOnly = True} | i <- [1 .. off]]
  r <- newResolver [] (pad ++ tableBindings t Nothing) frame Nothing hooks Nothing
  -- expression keys, resolved like the predicate, so a bound can match them structurally (§5.1)
  keyExprs <- forM (ixKeys ix0) $ \k -> case ikExpr k of
    Just (_, ke) -> (Just <$> resolve r ke Nothing) `catch` \(_ :: SqlError) -> pure Nothing
    Nothing -> pure Nothing
  let ix = ix0 {ixKeyExprs = keyExprs}
  case ixPredicate ix of
    Nothing -> pure (ix, Nothing)
    Just (_, p) -> do
      e <- (Just <$> resolve r p (Just tBool)) `catch` \(_ :: SqlError) -> pure Nothing
      pure (ix, e)

-- | planner.md §3.1: a WHERE proven never TRUE from literals alone.
whereContradiction :: Maybe Expression -> Bool
whereContradiction Nothing = False
whereContradiction (Just w) = any falseConjunct cs || columnContradiction cs
  where
    cs = conjunctsOf w
    falseConjunct c = case exFolded c of
      Just v -> isNull v || (tKind (vType v) == KBool && not (boolOf v))
      Nothing -> case exNode c of
        NParam _ v -> isNull v || (tKind (vType v) == KBool && not (boolOf v))
        NCompare op x y | estLiteral x && estLiteral y -> estIsNull x || estIsNull y || boundsContradict "=" x op y && op /= "<>"
        _ -> False
    columnContradiction = go []
      where
        go _ [] = False
        go seen (c : rest) = case bareCmp c of
          Just cmp@(col, _, lit)
            | estIsNull lit -> True
            | any (\(c2, o2, l2) -> c2 == col && boundsContradict o2 l2 (snd3 cmp) lit) seen -> True
            | otherwise -> go (cmp : seen) rest
          Nothing -> go seen rest
    snd3 (_, b, _) = b
    bareCmp c = case exNode c of
      NCompare op x y
        | op `elem` ["=", "<", "<=", ">", ">="] -> case (colOf x, colOf y) of
            (Just i, _) | estLiteral y -> Just (i, op, y)
            (_, Just i) | estLiteral x -> Just (i, flipO op, x)
            _ -> Nothing
      _ -> Nothing
    colOf e = case exNode e of
      NColumn i | isNothing (exFolded e) -> Just i
      _ -> Nothing
    flipO = \case
      "<" -> ">"
      "<=" -> ">="
      ">" -> "<"
      ">=" -> "<="
      o -> o

pkFixedWidth :: Table -> Bool
pkFixedWidth t = not (null (tblPrimaryKey t)) && all (\c -> fixedWidth (colType (tblColumns t !! c)) > 0) (tblPrimaryKey t)

-- | ORDER BY satisfied by primary-key order: Just reverse.
pkOrder :: Table -> [OrderKey] -> Maybe Bool
pkOrder t keys
  | null pk || null keys = Nothing
  | rev && length keys < length pk = Nothing
  | otherwise =
      if and [d == rev && c == pk !! i | (i, (c, d, _)) <- zip [0 ..] (take (length pk) keys)] then Just rev else Nothing
  where
    pk = tblPrimaryKey t
    (_, rev, _) = head keys

-- | Every B-tree whose column keys serve the ORDER BY keys, in name order: each element matched
-- (forward) or each inverted (backward, indexes.md §11.1), then any further keys a leading prefix of
-- the PK columns, each ASC.
indexOrders :: Table -> [(Index, Maybe Expression)] -> Maybe Expression -> [OrderKey] -> [(Index, Bool)]
indexOrders t preds wh keys
  | not (pkFixedWidth t) = []
  | otherwise =
      sortBy (comparing (encode . ixName . fst))
        [ (ix, backward)
        | (ix, p) <- preds
        , ixKind ix == 0
        , maybe True (\pe -> maybe False (\w -> all (\x -> any (structEq x) (conjunctsOf w)) (conjunctsOf pe)) wh) p
        , all ((>= 0) . ikColumn) (ixKeys ix)
        , length keys >= length (ixKeys ix)
        , let (heads, tailKeys) = splitAt (length (ixKeys ix)) keys
              forward = and [ikColumn k == c && ikDesc k == d && ikNullsFirst k == nf | (k, (c, d, nf)) <- zip (ixKeys ix) heads]
              inverted = and [ikColumn k == c && ikDesc k /= d && ikNullsFirst k /= nf | (k, (c, d, nf)) <- zip (ixKeys ix) heads]
              backward = not forward
        , forward || inverted
        , length tailKeys <= length (tblPrimaryKey t)
        , and [c == pc && not d | ((c, d, _), pc) <- zip tailKeys (tblPrimaryKey t)]
        ]

orderElided :: OrderChoice -> Bool
orderElided = \case
  OrdNone -> False
  _ -> True

-- | Whether the selected single-relation plan streams its scan under LIMIT (Go streamingScanEligible).
physStreaming :: Phys -> Shape -> Bool
physStreaming ph sh
  | isJust (shAgg sh) = False
  | shOrderCount sh == 0 = isJust (shLimit sh) && not (shDistinct sh)
  | otherwise = case phOrder ph of
      OrdPk _ -> cKind (phCand ph) `elem` [AkFull, AkPk, AkPkSet, AkGin, AkGist]
      OrdIndex ix _ -> cKind (phCand ph) /= AkFull && candidateIndexName (phCand ph) == Just (ixName ix)
      OrdNone -> False

topK :: Phys -> Shape -> Maybe Int64
topK ph sh = topKFor (phOrder ph) sh

topKFor :: OrderChoice -> Shape -> Maybe Int64
topKFor ord sh
  | isJust (shAgg sh) || shDistinct sh || isJust (shDistinctOn sh) || shOrderCount sh == 0 || orderElided ord = Nothing
  | otherwise = case shLimit sh of
      Nothing -> Nothing
      Just 0 -> Just 0
      Just l -> let o = maybe 0 id (shOffset sh) in if o > maxBound - l then Nothing else Just (o + l)

-- | Choose the cheapest complete single-relation pipeline (estimator.md §9.1).
choosePhys :: Table -> [(Index, Maybe Expression)] -> Shape -> Maybe [OrderKey] -> Phys
choosePhys t preds sh orderKeys =
  let cands = inventory 0 t preds True (const False) (shWhere sh)
      keys = maybe [] id orderKeys
      plainOrder = isNothing (shAgg sh) && shOrderCount sh > 0 && isJust orderKeys
      pkOk = if plainOrder then pkOrder t keys else Nothing
      ixOrders =
        if plainOrder && isNothing pkOk && not (shDistinct sh)
          then indexOrders t preds (shWhere sh) keys
          else []
      withOrder c
        | candidateHasStorageOrder c = maybe OrdNone OrdPk pkOk
        | otherwise = case [o | o@(ix, _) <- ixOrders, Just (ixName ix) == candidateIndexName c] of
            ((ix, b) : _) -> OrdIndex ix b
            [] -> OrdNone
      base = [(c, withOrder c) | c <- cands]
      orderOnly =
        [ (Candidate AkBtree (ixName ix) BFull False 0, OrdIndex ix b)
        | isJust (shLimit sh)
        , isNothing (shDistinctOn sh)
        , (ix, b) <- ixOrders
        , ixName ix `notElem` [cName c | (c, _) <- base, cKind c == AkBtree]
        ]
      pipelines = sortBy (comparing (\(c, _) -> (cKind c, encode (cName c)))) (base ++ orderOnly)
      scored = [((estCost (enEst (estimatePipeline (mk c o) sh)), provablyEmpty t c), mk c o) | (c, o) <- pipelines]
      mk c o = Phys t preds (realCandidate c o) o
      realCandidate c o = case (cBound c, o) of
        (BFull, OrdIndex _ _) -> c
        _ -> c
      -- on an exact cost tie a provably empty candidate wins (estimator.md §9.1)
      better ((cb, eb), _) ((ca, ea), _) = cb < ca || (cb == ca && eb && not ea)
   in snd (foldl1 (\a b -> if better b a then b else a) scored)

-- | The selected scan estimate for a pipeline candidate.
scanFor :: Phys -> Est
scanFor ph =
  let t = phTable ph
      est = scanEstimate t (phPreds ph) (phCand ph)
   in case (phOrder ph, cBound (phCand ph)) of
        (OrdIndex ix _, BFull) ->
          let u = eUnits est
           in est {eUnits = u {uPage = satAddE (fromIntegral (scanPageCount (ixTree ix))) (satMulE (eRows est) (fromIntegral (treeHeight (tblRows t)))), uFetch = eRows est}}
        _ -> est

-- | A base relation's Scan node for a selected candidate (no streaming cap).
scanNodeFor :: Table -> [(Index, Maybe Expression)] -> Candidate -> Int -> String -> Est -> ENode
scanNodeFor t _ c tch extra est =
  leafNode ("Scan " ++ displayName (tblName t)) (candidateDetail c ++ (if tch > 0 then "; touched=" ++ show tch else "") ++ extra) est

-- | The complete pipeline estimate, rendered as EXPLAIN nodes (estimator.md §8.3).
estimatePipeline :: Phys -> Shape -> ENode
estimatePipeline ph sh =
  let t = phTable ph
      contradiction = whereContradiction (shWhere sh)
      scan0 = if contradiction then emptyEst else scanFor ph
      streaming = isJust (shLimit sh) && not (shDistinct sh) && isNothing (shDistinctOn sh) && (physStreaming ph sh || isIndexOrder)
      isIndexOrder = case phOrder ph of
        OrdIndex _ _ -> True
        _ -> False
      scan =
        if streaming
          then
            let target = satAddE (maybe 0 id (shLimit sh)) (maybe 0 id (shOffset sh))
                cap = case shWhere sh of
                  Just w ->
                    let n = eRows scan0
                     in orderStatistic n (min n (estSel (predSel w) (eLogical scan0))) target
                  Nothing -> target
             in capScan cap scan0
          else scan0
      capScan cap0 e =
        let u = eUnits e
            old = uRow u
            cap = min (max 0 cap0) old
            delta = old - cap
            height = fromIntegral (treeHeight (tblRows t))
            pages
              | cap == old = uPage u
              | cKind (phCand ph) `elem` [AkBtree, AkGin, AkGist, AkIndexSet] && not (isFullBound (phCand ph)) = uPage u - min (uPage u) (satMulE delta height)
              | OrdIndex ix _ <- phOrder ph, isFullBound (phCand ph) = satAddE (clampPages cap (fromIntegral (scanPageCount (ixTree ix))) (fromIntegral (treeHeight (ixTree ix)))) (satMulE cap height)
              | otherwise = min (uPage u) (clampPages cap (fromIntegral (scanPageCount (tblRows t))) height)
            -- a streaming prefix fetches only the rows it reads (estimator.md §7)
            fetches
              | cKind (phCand ph) `elem` [AkBtree, AkGin, AkGist, AkIndexSet, AkPkSet] && not (isFullBound (phCand ph)) = min cap (uFetch u)
              | OrdIndex _ _ <- phOrder ph, isFullBound (phCand ph) = cap
              | otherwise = uFetch u
         in if cap == old then e else e {eRows = cap, eUnits = u {uRow = cap, uPage = pages, uFetch = fetches}}
      isFullBound c = case cBound c of
        BFull -> True
        _ -> False
      orderNote = case phOrder ph of
        OrdPk False -> "; ordered: pk ordered"
        OrdPk True -> "; ordered: pk ordered (reverse)"
        OrdIndex ix b -> "; ordered: index order: " ++ ixName ix ++ (if b then " (reverse)" else "")
        OrdNone -> ""
      scanDetail = candidateDetail (phCand ph) ++ (if shTouched sh > 0 then "; touched=" ++ show (shTouched sh) else "") ++ orderNote
      scanNode = leafNode ("Scan " ++ displayName (tblName t)) scanDetail scan
   in pipelineAbove scanNode sh (orderElided (phOrder ph)) (topKFor (phOrder ph) sh) contradiction

-- | The SELECT pipeline above a FROM tree's root node, in executor order (Go estimateSelectPlan):
-- residual Filter, Aggregate, Distinct, Sort, Limit; the outermost node owns projection and
-- row production (estimator.md §8.3).
pipelineAbove :: ENode -> Shape -> Bool -> Maybe Int64 -> Bool -> ENode
pipelineAbove fromNode0 sh elided topk contradiction =
  let -- a WHERE contradiction: every relation below the Filter estimates zero (explain.md §5)
      zeroTree n = n {enEst = emptyEst, enKids = map zeroTree (enKids n)}
      fromNode = if contradiction then zeroTree fromNode0 else fromNode0
      afterFilter = case shWhere sh of
        Nothing -> fromNode
        Just w ->
          let input = eRows (enEst fromNode)
              logical = estSel (predSel w) (eLogical (enEst fromNode))
              rows = min logical input
              u = addUnits (eUnits (enEst fromNode)) noUnits {uOps = satMulE (opNodes w) input, uOther = subqueryCost input w}
              detail = "conjuncts=" ++ show (length (conjunctsOf w)) ++ (if contradiction then "; contradiction" else "")
              -- an unchanged chain prints its written tree (a BETWEEN's comparisons nested), a sorted
              -- one its conjuncts left-deep
              chainSpell = filterSpell [w]
              verbose = "filter=" ++ chainSpell ++ (if contradiction then "; contradiction" else "")
           in (ENode "Filter" detail (Est rows logical u) [fromNode]) {enVerbose = Just verbose}
      afterAgg = case shAgg sh of
        Nothing -> afterFilter
        Just ag ->
          let input = eRows (enEst afterFilter)
              groupsN = length (agGroups ag)
              -- grouping sets: each set contributes its own groups (Go: rows × sets; one row per set
              -- with no keys)
              sets = fromIntegral (agSets ag)
              rows0
                | groupsN > 0 = (if sets > 1 then (`satMulE` sets) else id) (fromMaybe (min input (satPowE defaultDistinctValues groupsN)) (statGroupRows input (agGroups ag)))
                | sets > 1 = sets
                | otherwise = 1
              setsNote = if agSets ag > 1 then "; sets=" ++ show (agSets ag) else ""
              ops0 = satAddE (satMulE (opNodesList (agGroups ag)) input) (satMulE (opNodesList (agArgs ag)) input)
              (rows, ops) = case agHaving ag of
                Just h -> (estSel (predSel h) rows0, satAddE ops0 (satMulE (opNodes h) rows0))
                Nothing -> (rows0, ops0)
              subs = satAddE (subqueryCostList input (agGroups ag ++ agArgs ag)) (maybe 0 (subqueryCost rows0) (agHaving ag))
              u = addUnits (eUnits (enEst afterFilter)) noUnits {uOps = ops, uOther = satAddE subs (satMulE input (fromIntegral (agCount ag)))}
              detail = "groups=" ++ show groupsN ++ " aggs=" ++ show (agCount ag) ++ setsNote ++ maybe "" (\h -> "; having:conjuncts=" ++ show (length (conjunctsOf h))) (agHaving ag)
              verbose = "groups=" ++ show groupsN ++ " aggs=" ++ show (agCount ag) ++ setsNote ++ maybe "" (\h -> "; having=" ++ andChainSpell (conjunctsOf h)) (agHaving ag)
           in (ENode "Aggregate" detail (Est rows rows u) [afterFilter]) {enVerbose = Just verbose}
      afterWindow = case shWindow sh of
        Nothing -> afterAgg
        Just (es, nf) ->
          let e = enEst afterAgg
              rows = eRows e
              u = addUnits (eUnits e) noUnits {uOps = satMulE (opNodesList es) rows, uOther = satAddE (satMulE rows (fromIntegral nf)) (subqueryCostList rows es)}
           in ENode "Window" ("funcs=" ++ show nf) e {eUnits = u} [afterAgg]
      (afterDistinct, distinctInput) =
        if shDistinct sh
          then
            let input = eRows (enEst afterWindow)
                rows = fromMaybe (min input (satPowE defaultDistinctValues (length (shProj sh)))) (statGroupRows input (shProj sh))
             in (ENode "Distinct" "-" (Est rows rows (eUnits (enEst afterWindow))) [afterWindow], Just input)
          else (afterWindow, Nothing)
      sortOver below =
        if shOrderCount sh > 0 && not elided
          then
            let e = enEst below
                u = addUnits (eUnits e) noUnits {uOps = satMulE (opNodesList (shOrderExprs sh)) (eRows e), uOther = subqueryCostList (eRows e) (shOrderExprs sh)}
                detail = "keys=" ++ show (shOrderCount sh) ++ maybe "" (\k -> ", top-k=" ++ show k) topk
             in ENode "Sort" detail e {eUnits = u} [below]
          else below
      -- DISTINCT ON dedups after its sort (explain.md §4): Distinct on=N renders above the Sort
      afterSort = case shDistinctOn sh of
        Nothing -> sortOver afterDistinct
        Just keys ->
          let sorted = sortOver afterWindow
              input = eRows (enEst sorted)
              rows = fromMaybe (min input (satPowE defaultDistinctValues (length keys))) (statGroupRows input keys)
           in ENode "Distinct" ("on=" ++ show (length keys)) (Est rows rows (eUnits (enEst sorted))) [sorted]
      afterLimit =
        if isJust (shLimit sh) || isJust (shOffset sh)
          then
            let e = enEst afterSort
                rows = windowRows (eRows e) (shLimit sh) (shOffset sh)
                detail = unwords (["limit=" ++ show l | Just l <- [shLimit sh]] ++ ["offset=" ++ show o | Just o <- [shOffset sh]])
             in ENode "Limit" (if null detail then "-" else detail) (Est rows rows (eUnits e)) [afterSort]
          else afterSort
      root = afterLimit
      re = enEst root
      projRows = maybe (eRows re) id distinctInput
      ru = addUnits (eUnits re) noUnits {uOps = satMulE (opNodesList (shProj sh)) projRows, uProduced = eRows re, uOther = subqueryCostList projRows (shProj sh)}
   in root {enEst = re {eUnits = ru}, enOutput = Just ("output=[" ++ intercalate ", " (map spell (shProj sh)) ++ "]")}

-- | Charge only the streaming scan's up-front block (a LIMIT 0 window).
physStart :: Phys -> Meter -> IO ()
physStart ph m = case (phOrder ph, cBound (phCand ph)) of
  (OrdIndex ix _, BFull) -> chargeN m (fromIntegral (scanPageCount (ixTree ix)) * costPageRead) >> guard m
  _ -> accessBlockOnly m (phTable ph) (phCand ph)

-- | Run the selected access path, feeding decoded rows (storage_row_read per row) to the sink.
physSource :: Phys -> Bool -> (Entry -> IO [Value]) -> Meter -> ([Value] -> IO Bool) -> IO ()
physSource ph lazy decode m sink = do
  let t = phTable ph
      deliver e = do
        chargeN m costStorageRowRead
        guard m
        vals <- decode e
        sink vals
      rev = case phOrder ph of
        OrdPk r -> r
        OrdIndex _ b -> b
        _ -> False
      backIndex = case phOrder ph of
        OrdIndex _ b -> b
        _ -> False
  case (phOrder ph, cBound (phCand ph)) of
    (OrdIndex ix b, BFull) -> walkIndex m t ix b deliver
    _
      | lazy || backIndex -> streamAccess m t (phCand ph) rev deliver
      | otherwise -> do
          es <- runAccess m t (phCand ph)
          let go [] = pure ()
              go (e : rest) = do
                c <- deliver e
                if c then go rest else pure ()
          go (if rev then reverse es else es)

_unusedP :: (B.ByteString, Expr)
_unusedP = (B.empty, Default)
