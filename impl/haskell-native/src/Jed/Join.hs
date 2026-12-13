-- | Multi-relation SELECT planning (planner.md §3.2–§3.5, §4 rules 1–3 and 6–8; estimator.md
-- §8.2/§9.2/§10; cost.md §3 "JOIN"): WHERE and ON scan pushdown, per-relation access paths, the
-- index-nested-loop / hash / nested-loop step algorithms, the fixed authored-order policy for fenced
-- shapes and the costed left-deep search for INNER/CROSS islands, and execution in the selected
-- physical order with every row placed in its source slot interval.
module Jed.Join
  ( LeafIn (..)
  , LeafKind (..)
  , EdgeIn (..)
  , hashSafeConjunct
  , Prepared (..)
  , Choice (..)
  , prepareJoin
  , nonTrappingFunctions
  , keyTuple
  , fnv1a
  , hashWidth
  ) where

import Control.Monad (foldM, forM, forM_, unless, when)
import Data.Bits (shiftL, xor, (.&.))
import qualified Data.ByteString as B
import Data.IORef
import qualified Data.IntSet as IS
import Data.Int (Int64)
import Jed.Payload (entryBytes, rowBytesMasked)
import Data.List (minimumBy, sortBy, sortOn)
import Jed.Verbose (andChainSpell, filterSpell)
import qualified Data.Map.Strict as M
import Data.Maybe (catMaybes, fromMaybe, isJust, isNothing, listToMaybe, mapMaybe)
import Data.Ord (comparing)
import Data.Word (Word64)
import Jed.Access
import Jed.Ast (Name)
import qualified Jed.Ast as A
import Jed.Casts (kindId, throwR)
import Jed.Catalog
import Jed.Encoding (encodeKey, fixedWidth, valueWidth)
import Jed.Estimate
import Jed.Patterns (similarEscape)
import Jed.Regex (compileRegex, defaultMode, foldPattern, Mode (..))
import Jed.Expr hiding (cName)
import Jed.Gen.Costs
import Jed.Gen.Functions (FunctionFact (..), functionFacts)
import Jed.Meter
import Jed.Physical
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Cell (rowValues)
import Jed.Types
import Jed.Gen.Scalars (castFacts)
import Jed.Utf8 (encode)
import Jed.Value

data LeafKind = LBase | LDerived | LCte | LSrf | LCatalog | LOther
  deriving (Eq)

-- | One FROM input in authored order.
data LeafIn = LeafIn
  { liBindings :: [Binding]
  , liRun :: Meter -> ([Value] -> IO Bool) -> IO ()
  , liBase :: Maybe Table
  , liLabel :: String
  , liBody :: Maybe ENode
  , liLateral :: Bool
  , liKind :: LeafKind
  }

-- | The join introducing leaf k+1: its kind and complete resolved ON.
data EdgeIn = EdgeIn
  { eiKind :: String
  , eiOn :: Maybe Expression
  , eiMovedWhole :: Bool -- ^ all authored conjuncts are already in a derived body
  , eiHashBlocked :: Bool -- ^ an ON conjunct moved into a derived body is not hash-safe
  }

data Leaf = Leaf
  { lOrd :: Int
  , lOff :: Int
  , lWidth :: Int
  , lIn :: LeafIn
  , lPreds :: [(Index, Maybe Expression)]
  , lPushed :: [Expression] -- ^ the scan-pushed filter's conjuncts, cost-ordered
  , lAccessPred :: Maybe Expression -- ^ WHERE plus pushed ON conjuncts (the access predicate)
  , lInventory :: [Candidate]
  }

data Algorithm = AlgINL | AlgHash | AlgNested
  deriving (Eq, Ord)

data Access = Access {acCand :: Candidate, acINL :: Bool, acOnIndex :: Int}

data Step = Step {stAlg :: Algorithm, stOns :: [Int], stKeys :: [(Int, Int, SqlType)]}

-- | A (partial) left-deep physical plan.
data State = State
  { sOrder :: [Int]
  , sAccess :: [Access]
  , sSteps :: [Step]
  , sEst :: Est
  , sOrdered :: Bool
  }

data Prepared = Prepared
  { pResidual :: Maybe Expression -- ^ the post-join WHERE residual
  , pChoose :: Shape -> Maybe [OrderKey] -> IS.IntSet -> Choice
  }

data Choice = Choice
  { chNode :: ENode -- ^ the FROM tree's root node
  , chPkOrdered :: Bool -- ^ ORDER BY served by the driver's PK order (the join top-N)
  , chRun :: Meter -> ([Value] -> IO Bool) -> IO ()
  , chRunZero :: Meter -> IO () -- ^ a LIMIT 0 window over a join top-N: no final-step work
  }

-- Pushdown safety (planner.md §3.5) -----------------------------------------------------------------

nonTrappingFunctions :: [String]
nonTrappingFunctions = [ffName f | f <- functionFacts, not (ffTraps f), all (\g -> not (ffTraps g)) [g | g <- functionFacts, ffName g == ffName f]]

valueSafe :: Expression -> Bool
valueSafe e = case (exFolded e, exNode e) of
  (Just _, _) -> True
  (_, NColumn _) -> True
  (_, NParam _ _) -> True
  (_, NConst) -> True
  (_, NCall n os) | n `elem` ["substr", "substring"] -> case os of
    [s, i] -> sliceSafe s i
    [s, i, len] -> sliceSafe s i && isInteger (exType len) && maybe False (\v -> isNull v || intOf v >= 0) (planLiteral len)
    _ -> False
  (_, NCall "regexp_like" (s : p : flags)) -> valueSafe s && provenRegexpLike p flags
  (_, NCall n os) -> n `elem` nonTrappingFunctions && all valueSafe os
  (_, NAdmitted "cast" [x]) -> castSafe (exType x) (exType e) && valueSafe x
  -- an integer / or % by a plan-time literal that is NULL or outside {0, -1} (planner.md §3.5)
  (_, NAdmitted k [x, d]) | k `elem` ["arith/", "arith%"] -> valueSafe x && maybe False divisorOk (planLiteral d)
  _ -> False
  where
    sliceSafe s i = tKind (exType s) `elem` [KText, KBytea] && isInteger (exType i) && valueSafe s && valueSafe i
    divisorOk v = isNull v || (let i = toInteger (intOf v) in i /= 0 && i /= -1)
    -- only a cast pair the catalog classifies traps = false (functions.md §15); an identity cast
    -- has no row
    castSafe from to = any (\(f, t, _, traps, _) -> not traps && f == kindId (tKind from) && t == kindId (tKind to)) castFacts

-- A case-insensitive pattern needs the precompiled program. A parameter
-- can prove only a case-sensitive match. Never run the match in the proof.
provenRegexpLike :: Expression -> [Expression] -> Bool
provenRegexpLike p fs = case (planLiteral p, traverse planLiteral fs) of
  (Just patternValue, Just flags)
    | any isNull (patternValue : flags) -> True
    | all (== 'i') options && (null options || all (isJust . exFolded) (p : fs)) ->
        let patternText = textOf patternValue
         in either (const False) (const True) (compileRegex defaultMode (if null options then patternText else foldPattern patternText))
    where options = concatMap textOf flags
  _ -> False

pushSafe :: Expression -> Bool
pushSafe e = case exFolded e of
  Just _ -> True
  Nothing -> case exNode e of
    NAnd l r -> pushSafe l && pushSafe r
    NOr l r -> pushSafe l && pushSafe r
    NChain cs -> all pushSafe cs
    NIn _ cs -> all pushSafe cs
    NAdmitted "not" [x] -> pushSafe x
    NCompare op x y -> op `elem` ["=", "<>", "<", "<=", ">", ">="] && valueSafe x && valueSafe y
    NAdmitted k os | k `elem` ["isnull", "isnotnull", "distinct", "notdistinct"] -> all valueSafe os
    NColumn _ -> True
    -- a proven LIKE (planner.md §3.5): a plan-time literal pattern that is NULL or has no unpaired
    -- trailing escape; an unbound parameter is never proven
    NCall op [x, p] | op `elem` ["like", "not like", "ilike", "not ilike"] -> valueSafe x && provenPattern p
    -- a regular expression whose pattern compiles at plan time: a constant compiled at resolve, or
    -- a bound case-sensitive parameter that is NULL or compiles (planner.md §3.5)
    NCall op [x, p] | op `elem` ["~", "!~", "~*", "!~*", "similar", "not similar"] -> valueSafe x && provenRegex op p
    _ -> tKind (exType e) == KBool && valueSafe e
  where
    provenRegex op p = case (exFolded p, exNode p) of
      (Just _, _) -> True
      (_, NCall "similar_to_escape" args) | op `elem` ["similar", "not similar"] ->
        case traverse planLiteral args of
          Just (pat : esc)
            | any isNull (pat : esc) -> True
            | otherwise -> either (const False) (const True)
                (similarEscape (textOf pat) (textOf <$> listToMaybe esc) >>= compileRegex defaultMode {mDotAll = True})
          _ -> False
      (_, NParam _ v) | op `elem` ["~", "!~"], not (isUnboundParam v) ->
        isNull v || either (const False) (const True) (compileRegex defaultMode (textOf v))
      _ -> False
    provenPattern p = case (exFolded p, exNode p) of
      (Just v, _) -> patternOk v
      (_, NParam _ v) | not (isUnboundParam v) -> patternOk v
      _ -> False
    patternOk v
      | isNull v = True
      | otherwise = case vDatum v of
          DText t -> pairs t
          _ -> False
    pairs t = case t of
      [] -> True
      ('\\' : _ : rest) -> pairs rest
      ['\\'] -> False
      (_ : rest) -> pairs rest

-- | A plan-time literal's value: a folded constant or a bound parameter of the custom plan.
planLiteral :: Expression -> Maybe Value
planLiteral d = case (exFolded d, exNode d) of
  (Just v, _) -> Just v
  (_, NParam _ v) | not (isUnboundParam v) -> Just v
  _ -> Nothing

-- | Global column slots an expression reads (Nothing when it has an outer reference or subquery).
columnSlots :: Expression -> Maybe [Int]
columnSlots e = case exFolded e of
  Just _ -> Just []
  Nothing -> case exNode e of
    NColumn i -> Just [i]
    NOuter _ -> Nothing
    NSub {} -> Nothing
    NInSub {} -> Nothing
    NNotInSub {} -> Nothing
    NParam _ _ -> Just []
    NConst -> Just []
    NCompare _ x y -> (++) <$> columnSlots x <*> columnSlots y
    NAnd l r -> (++) <$> columnSlots l <*> columnSlots r
    NOr l r -> (++) <$> columnSlots l <*> columnSlots r
    NAdmitted _ os -> concat <$> mapM columnSlots os
    NCall _ os -> concat <$> mapM columnSlots os
    NIn _ cs -> concat <$> mapM columnSlots cs
    NChain cs -> concat <$> mapM columnSlots cs
    NLeaf -> if exConstant e then Just [] else Nothing

relationOf :: [Leaf] -> Int -> Maybe Int
relationOf ls i = case [lOrd l | l <- ls, i >= lOff l, i < lOff l + lWidth l] of
  (o : _) -> Just o
  [] -> Nothing

-- | The single relation every referenced column belongs to.
soleRelation :: [Leaf] -> Expression -> Maybe Int
soleRelation ls e = case columnSlots e of
  Just cols@(_ : _) -> case mapMaybe (relationOf ls) cols of
    rs@(r : _) | length rs == length cols && all (== r) rs -> Just r
    _ -> Nothing
  _ -> Nothing

-- | A left-deep AND over resolved conjuncts (n − 1 AND nodes, short-circuit).
andChain :: [Expression] -> Maybe Expression
andChain [] = Nothing
andChain [x] = Just x
andChain xs =
  Just
    (mkExpr tBool $ \m -> do
        chargeN m (fromIntegral (length xs - 1) * costOperatorEval)
        let go [] = pure (vBool True)
            go (c : cs) = do
              v <- exRun c m
              if isNull v || not (boolOf v) then pure v else go cs
        go xs)
      {exNode = NChain xs}

-- | Cost order for a rebuilt pushed filter (planner.md §3.0): node count, stable.
costOrder :: [Expression] -> [Expression]
costOrder = map snd . sortBy (comparing fst) . map (\x -> (opNodes x, x))

-- Preparation ----------------------------------------------------------------------------------------

prepareJoin :: ([Probe], [Probe]) -> [LeafIn] -> [[(Index, Maybe Expression)]] -> [EdgeIn] -> Frame -> Maybe Expression -> Prepared
prepareJoin (leafProbes, stepProbes) ins predsPer edges frame wh =
  let offs = scanl (+) 0 (map (length . liBindings) ins)
      n = length ins
      leaves0 = [Leaf o off (length (liBindings li)) li ps [] Nothing [] | (o, li, off, ps) <- zip4' [0 ..] ins offs predsPer]
      contradiction = whereContradiction wh
      -- NULL-extension marks (planner.md §3.2)
      extended i = or [ (eiKind e == "left" && i == k + 1) || (eiKind e == "right" && i <= k) || (eiKind e == "full" && i <= k + 1) | (k, e) <- zip [0 ..] edges ]
      extendedBefore k i = or [ (eiKind e == "left" && i == j + 1) || (eiKind e == "right" && i <= j) || (eiKind e == "full" && i <= j + 1) | (j, e) <- zip [0 ..] (take k edges) ]
      lateralAt i = liLateral (ins !! i)
      -- ON pushdown (§3.3): per edge, conjunct -> target relation
      onPush =
        [ [ (c, target)
          | c <- maybe [] conjunctsOf (eiOn e)
          , let target = case soleRelation leaves0 c of
                  Just i
                    | pushSafe c && not (lateralAt i) && allowed k (eiKind e) i -> Just i
                  _ -> Nothing
          ]
        | (k, e) <- zip [0 ..] edges
        ]
      allowed k kind i = case kind of
        "inner" -> i <= k + 1 && (i == k + 1 || not (extendedBefore k i))
        "cross" -> i <= k + 1 && (i == k + 1 || not (extendedBefore k i))
        "left" -> i == k + 1
        "right" -> i <= k && not (extendedBefore k i)
        _ -> False
      -- WHERE scan pushdown (§3.2), only with two or more relations
      wherePush =
        [ (c, target)
        | c <- maybe [] conjunctsOf wh
        , let target = case soleRelation leaves0 c of
                Just i | n >= 2 && not contradiction && pushSafe c && not (lateralAt i) && not (extended i) -> Just i
                _ -> Nothing
        ]
      pushedOn i = [c | ons <- onPush, (c, Just t) <- ons, t == i]
      pushedFor i = costOrder (pushedOn i ++ [c | (c, Just t) <- wherePush, t == i])
      -- On a NULL-extended input an expression bound may accept the
      -- unmatched row after discarding a real match. A partial scan that
      -- uses pushed ON terms must prove its predicate from ON alone (§9.3).
      ordinaryIndexes l
        | extended i && isJust wh =
            [ (ix, p) | (ix, p) <- lPreds l
                      , all ((>= 0) . ikColumn) (take 1 (ixKeys ix))
                      , null (pushedOn i) || partialImplied (pushedOn i) p ]
        | otherwise = lPreds l
        where i = lOrd l
      -- an ON nothing was pushed out of stays the resolved expression, so EXPLAIN (VERBOSE) prints
      -- its written tree when the cost sort left it in order (planner.md §3.0)
      residualOn k
        | eiMovedWhole (edges !! k) = Nothing
        | all (isNothing . snd) (onPush !! k), Just o <- eiOn (edges !! k) = Just o
        | otherwise = andChain [c | (c, Nothing) <- onPush !! k]
      residualWhere =
        if any (isJust . snd) wherePush then andChain [c | (c, Nothing) <- wherePush] else wh
      accessPred i = andChain' (maybe [] conjunctsOf wh ++ pushedOn i)
      andChain' [] = Nothing
      andChain' xs = Just ((constExpr (vBool True)) {exNode = NChain xs, exFolded = Nothing})
      leaves =
        [ l
            { lPushed = pushedFor (lOrd l)
            , lAccessPred = accessPred (lOrd l)
            , lInventory = case liBase (lIn l) of
                Just t -> inventory (lOff l) t (ordinaryIndexes l) False (const False) (accessPred (lOrd l))
                Nothing -> []
            }
        | l <- leaves0
        ]
      env = Env leaves edges (map residualOn [0 .. length edges - 1]) residualWhere frame (sum (map lWidth leaves)) IS.empty leafProbes stepProbes
   in Prepared residualWhere (choose env)

zip4' :: [a] -> [b] -> [c] -> [d] -> [(a, b, c, d)]
zip4' (a : as) (b : bs) (c : cs) (d : ds) = (a, b, c, d) : zip4' as bs cs ds
zip4' _ _ _ _ = []

data Env = Env
  { evLeaves :: [Leaf]
  , evEdges :: [EdgeIn]
  , evResOn :: [Maybe Expression]
  , evResWhere :: Maybe Expression
  , evFrame :: Frame
  , evWidth :: Int
  , evTouched :: IS.IntSet -- ^ the plan's touched columns: the query-memory row mask (memory.md §3)
  , evLeafProbes :: [Probe] -- ^ EXPLAIN ANALYZE: per leaf (authored order) and per join step (explain.md §3)
  , evStepProbes :: [Probe]
  }

isBaseLeaf :: Leaf -> Bool
isBaseLeaf l = liKind (lIn l) == LBase && not (liLateral (lIn l))

-- | A partial-index predicate no all-NULL row satisfies: a conjunction of comparisons, LIKE and
-- IS NOT NULL tests (an IS NULL, OR, or IS [NOT] DISTINCT FROM may hold for a NULL-extended row).
nullRejectingPredicate :: A.Expr -> Bool
nullRejectingPredicate e = case e of
  A.Paren x -> nullRejectingPredicate x
  A.Stored _ x -> nullRejectingPredicate x
  A.Binary "and" a b -> nullRejectingPredicate a || nullRejectingPredicate b
  A.Binary op _ _ -> op `elem` ["=", "<>", "!=", "<", "<=", ">", ">=", "like", "ilike", "not like", "not ilike"]
  A.Unary "is not null" _ -> True
  A.In _ _ Nothing False -> True
  _ -> False

-- INL inventory (cost.md §3 "JOIN"; Go inventoryINLCandidates) -----------------------------------

-- | Sibling-dependent access paths of an inner base relation, bound by columns of the physical left.
inlCandidates :: Env -> Leaf -> (Int -> Bool) -> Maybe Expression -> Maybe Expression -> [Candidate]
inlCandidates _ l sibling on whereF = case liBase (lIn l) of
  Nothing -> []
  Just t ->
    let -- an ON conjunct also pushed into the leaf appears once
        dedupConj = foldr (\c acc -> if isJust (exSyntax c) && any (\d -> exSyntax d == exSyntax c) acc then acc else c : acc) []
        pred' = case catMaybes [on, whereF] of
          [] -> Nothing
          xs -> Just ((constExpr (vBool True)) {exNode = NChain (reverse (dedupConj (reverse (concatMap conjunctsOf xs)))), exFolded = Nothing})
        cands = inventory (lOff l) t (lPreds l) False sibling pred'
        keep c = cSibling c && case (cKind c, cBound c) of
          (AkPk, _) -> True
          (AkBtree, _) -> True
          (AkPkSet, _) -> True
          (AkIndexSet, _) -> True
          (AkGin, _) -> True
          (AkGist, _) -> True
          _ -> False
     in [c | c <- cands, keep c, inlShape c]
  where
    -- the B-tree INL bound is a single leading-column equality (Go: column-only, equality only)
    inlShape c = case cKind c of
      AkBtree -> True
      _ -> True

-- | A non-trapping leaf equality/inequality the hash join tolerates beside its keys.
hashSafeConjunct :: Expression -> Bool
hashSafeConjunct c = case exNode c of
  NCompare op x y -> op `elem` ["=", "<>"] && safeLeaf x && safeLeaf y
  _ -> False
  where
    safeLeaf x = case (exFolded x, exNode x) of
      (Just _, _) -> True
      (_, NColumn _) -> True
      _ -> False

-- | Hash keys for appending `inner` after the physical left `outers` over the given ON edges.
hashKeys :: Env -> [Int] -> Int -> [Int] -> Maybe [(Int, Int, SqlType)]
hashKeys = hashKeysWith pushSafe

-- | The staged hash rule (planner.md §5 rule 3) keeps the leaf gate: every non-key ON conjunct an
-- `=` or `<>` between columns or literals; the costed candidates admit what the safe gate admits.
hashKeysStaged :: Env -> [Int] -> Int -> [Int] -> Maybe [(Int, Int, SqlType)]
hashKeysStaged = hashKeysWith hashSafeConjunct

hashKeysWith :: (Expression -> Bool) -> Env -> [Int] -> Int -> [Int] -> Maybe [(Int, Int, SqlType)]
hashKeysWith leafSafe env outers inner onIdx
  | null onIdx = Nothing
  | any (\k -> isNothing (eiOn (evEdges env !! k))) onIdx = Nothing
  | any (\k -> eiHashBlocked (evEdges env !! k)) onIdx = Nothing
  | otherwise =
      let conj = concat [conjunctsOf c | k <- onIdx, Just c <- [eiOn (evEdges env !! k)]]
          leaves = evLeaves env
          inRange o i = let l = leaves !! o in i >= lOff l && i < lOff l + lWidth l
          isOuter i = any (`inRange` i) outers
          keyOf c = case exNode c of
            NCompare "=" x y | NColumn a <- exNode x, NColumn b <- exNode y, isNothing (exFolded x), isNothing (exFolded y) ->
              let (lft, rgt) = if inRange inner a && isOuter b then (b, a) else (a, b)
               in if isOuter lft && inRange inner rgt && exType x == exType y && hashable (exType x) then Just (lft, rgt, exType x) else Nothing
            _ -> Nothing
       in if all leafSafe conj
            then case mapMaybe keyOf conj of
              [] -> Nothing
              ks -> Just ks
            else Nothing
  where
    hashable t = tKind t `notElem` [KComposite, KRecord, KJson, KJsonb, KJsonpath] && (tKind t `notElem` [KArray, KRange] || maybe False (\e -> tKind e `notElem` [KComposite, KRecord, KJson, KJsonb, KJsonpath, KArray]) (tElement t))

-- Estimation ------------------------------------------------------------------------------------------

relationEst :: Env -> Leaf -> Access -> Est
relationEst _ l acc = case liBase (lIn l) of
  Just t ->
    let base = scanEstimate t (lPreds l) (acCand acc)
     in case lPushed l of
          [] -> base
          ps ->
            let f = fromMaybe (constExpr (vBool True)) (andChain ps)
                s = predSel f
                scanRows = eRows base
                logical = estSel s (eLogical base)
                rows = if acINL acc then estSel s scanRows else min logical scanRows
             in Est rows logical (addUnits (eUnits base) noUnits {uOps = satMulE (opNodes f) scanRows})
  Nothing ->
    let produced = maybe emptyEst enEst (liBody (lIn l))
     in case lPushed l of
          [] -> produced
          ps ->
            let f = fromMaybe (constExpr (vBool True)) (andChain ps)
                logical = estSel (predSel f) (eLogical produced)
             in Est (min logical (eRows produced)) logical (addUnits (eUnits produced) noUnits {uOps = satMulE (opNodes f) (eRows produced)})

relationNode :: Env -> IS.IntSet -> Leaf -> Access -> Est -> ENode
relationNode env tch l acc est =
  let touchedN = IS.size (IS.filter (\i -> i >= lOff l && i < lOff l + lWidth l) tch)
      pushedNote = case lPushed l of
        [] -> ""
        ps -> "; filter:conjuncts=" ++ show (length ps)
      pushedVerbose = case lPushed l of
        [] -> ""
        ps -> "; filter=" ++ andChainSpell ps
   in case liBase (lIn l) of
        Just t ->
          let base = candidateDetail (acCand acc) ++ (if touchedN > 0 then "; touched=" ++ show touchedN else "")
           in (leafNode ("Scan " ++ displayName (tblName t)) (base ++ pushedNote) est) {enVerbose = Just (base ++ pushedVerbose)}
        Nothing ->
          let detailWith f = case (lPushed l, liKind (lIn l), liBody (lIn l)) of
                ([], LCatalog, Just b) -> enDetail b
                (ps, LCatalog, Just b) -> enDetail b ++ "; " ++ f ps
                ([], _, _) -> "-"
                (ps, _, _) -> f ps
              detail = detailWith (\ps -> "filter:conjuncts=" ++ show (length ps))
              vdetail = detailWith (\ps -> "filter=" ++ andChainSpell ps)
              withV n = n {enVerbose = Just vdetail}
           in withV $ if liKind (lIn l) == LCatalog then ENode (liLabel (lIn l)) detail est [] else if liKind (lIn l) `elem` [LSrf, LCte]
                then ENode (if liKind (lIn l) == LSrf then maybe (liLabel (lIn l)) enLabel (liBody (lIn l)) else liLabel (lIn l)) detail est []
                else ENode (liLabel (lIn l)) detail est (maybe [] pure (liBody (lIn l)))
  where
    _ = env

hashWidth :: SqlType -> Int64
hashWidth t = let w = valueWidth t in if w > 0 && tKind t `notElem` [KText, KBytea, KDecimal] then fromIntegral w else defaultVariableKeyBytes

-- | The left-deep join tree's estimate in physical order (Go estimateNWayJoinTree), with the final
-- step's ordered-LIMIT discount when the driver order serves the query.
treeEstimate :: Env -> IS.IntSet -> State -> Maybe (Shape, Bool) -> (Est, ENode)
treeEstimate env tch st topN = go (length (sOrder st))
  where
    leaves = evLeaves env
    go 1 =
      let o = head (sOrder st)
          acc = head (sAccess st)
          e = relationEst env (leaves !! o) acc
       in (e, withProbe (evLeafProbes env !! o) (relationNode env tch (leaves !! o) acc e))
    go k =
      let (outerE, outerN) = go (k - 1)
          innerO = sOrder st !! (k - 1)
          acc = sAccess st !! (k - 1)
          step = sSteps st !! (k - 2)
          innerLeaf = leaves !! innerO
          innerPer = relationEst env innerLeaf acc
          bound = acINL acc
          lateral = liLateral (lIn innerLeaf) && not (any (`elem` ["right", "full"]) [eiKind (evEdges env !! i) | i <- stOns step])
          fullPairs = satMulE (eRows outerE) (eRows innerPer)
          fullLogical0 = if bound then fullPairs else satMulE (eLogical outerE) (eLogical innerPer)
          ons = [c | i <- stOns step, Just c <- [evResOnFull i]]
          applyOn rows = foldl (\r c -> estSel (predSel c) r) rows ons
          -- Hash keys covering a complete primary key prove at most
          -- one match per opposite row (estimator.md §7.2). A prefix of
          -- two or more relations can already contain duplicates.
          covers l slots = case liBase (lIn l) of
            Just table | not (null (tblPrimaryKey table)) ->
              all (\c -> lOff l + c `elem` slots) (tblPrimaryKey table)
            _ -> False
          oneInner = covers innerLeaf [i | (_, i, _) <- stKeys step]
          oneOuter = k == 2 && covers (leaves !! head (sOrder st)) [i | (i, _, _) <- stKeys step]
          matches population pairs
            | bound = pairs
            | stAlg step == AlgHash = minimum (applyOn pairs : [population outerE | oneInner] ++ [population innerPer | oneOuter])
            | otherwise = applyOn pairs
          fullRows1 = matches eRows fullPairs
          fullLogical1 = matches eLogical fullLogical0
          kinds = [eiKind (evEdges env !! i) | i <- stOns step]
          stepKind
            | any (`elem` ["left", "right", "full"]) kinds = head [x | x <- kinds, x `elem` ["left", "right", "full"]]
            | null (stOns step) = "cross"
            | otherwise = "inner"
          (fullRows2, fullLogical2)
            | stepKind `elem` ["left", "full"] = (max fullRows1 (eRows outerE), max fullLogical1 (eLogical outerE))
            | otherwise = (fullRows1, fullLogical1)
          (fullRows, fullLogical)
            | stepKind `elem` ["right", "full"] = (max fullRows2 (eRows innerPer), max fullLogical2 (eLogical innerPer))
            | otherwise = (fullRows2, fullLogical2)
          finalStep = k == length (evLeaves env)
          (outerCalls, delivered) = case topN of
            Just (sh, True) | finalStep, Just lim <- shLimit sh ->
              let target = satAddE lim (fromMaybe 0 (shOffset sh))
                  post = maybe fullRows (\w -> estSel (predSel w) fullRows) (evResWhere env)
               in if target == 0
                    then (0, 0)
                    else
                      if post > target && fullRows > 0
                        then
                          let oc = min (eRows outerE) (ceilMulDiv target (eRows outerE) post)
                           in (oc, min fullRows (ceilMulDiv oc fullRows (eRows outerE)))
                        else (eRows outerE, fullRows)
            _ -> (eRows outerE, fullRows)
          (innerE, visited)
            | bound || lateral = let r = repeatEst outerCalls innerPer in (r, eRows r)
            | outerCalls < eRows outerE = (innerPer, ceilMulDiv outerCalls fullPairs (eRows outerE))
            | otherwise = (innerPer, fullPairs)
          rootUnits0 = addUnits (eUnits outerE) (eUnits innerE)
          (rootUnits1, invocations) = case stAlg step of
            AlgHash ->
              let ws = [(hashWidth t, hashWidth t) | (_, _, t) <- stKeys step]
                  buildBytes = foldl satAddE 0 (map fst ws)
                  probeBytes = foldl satAddE 0 (map snd ws)
                  framed = foldl satAddE 0 [satAddE 4 (min a b) | (a, b) <- ws]
                  -- Unmatched probes add a LEFT row but verify no entry.
                  matched = if outerCalls < eRows outerE then ceilMulDiv outerCalls fullRows1 (eRows outerE) else fullRows1
                  extra = satAddE (satMulE (eRows innerPer) buildBytes) (satAddE (satMulE outerCalls probeBytes) (satMulE matched framed))
               in (addUnits rootUnits0 noUnits {uOther = extra}, matched)
            _ -> (rootUnits0, visited)
          onNodes = foldl satAddE 0 (map opNodes resOns)
          resOns = [c | i <- stOns step, Just c <- [evResOn env !! i]]
          subs = foldl satAddE 0 (map (subqueryCost invocations) resOns)
          rootUnits = addUnits rootUnits1 noUnits {uOps = satMulE onNodes invocations, uOther = subs}
          rootE = Est delivered fullLogical rootUnits
          innerNode0 = withProbe (evLeafProbes env !! innerO) (relationNode env tch innerLeaf acc innerE)
          -- a lateral inner re-runs per outer row: its whole subtree renders the repeated estimate
          repeatTree x nd = nd {enEst = repeatEst x (enEst nd), enKids = map (repeatTree x) (enKids nd)}
          innerNode = if lateral && not bound then innerNode0 {enKids = map (repeatTree outerCalls) (enKids innerNode0)} else innerNode0
          label = if stAlg step == AlgHash then "Hash Join" else "Nested Loop"
          keysNote = if stAlg step == AlgHash then "; keys=" ++ show (length (stKeys step)) else ""
          detail = stepKind ++ keysNote ++ (if null resOns then "" else "; on:conjuncts=" ++ show (sum (map (length . conjunctsOf) resOns)))
          vdetail = stepKind ++ keysNote ++ (if null resOns then "" else "; on=" ++ filterSpell resOns)
       in (rootE, (ENode label detail rootE [outerN, innerNode]) {enProbe = Just (evStepProbes env !! (k - 1)), enPreloadedInner = Just (not (bound || lateral)), enVerbose = Just vdetail})
    -- selectivity uses the residual ON (estimator.md §8.3)
    evResOnFull i = evResOn env !! i

withProbe :: Probe -> ENode -> ENode
withProbe p n = n {enProbe = Just p}

ceilMulDiv :: Int64 -> Int64 -> Int64 -> Int64
ceilMulDiv a b d
  | a <= 0 || b <= 0 || d <= 0 = 0
  | otherwise =
      let q = (toInteger a * toInteger b + toInteger d - 1) `div` toInteger d
       in if q > toInteger maxEstimate then maxEstimate else fromInteger q

repeatEst :: Int64 -> Est -> Est
repeatEst n (Est r l u) = Est (satMulE r n) (satMulE l n) (repeatUnits n u)

-- Search ----------------------------------------------------------------------------------------------

kindRank :: Candidate -> (AccessKind, B.ByteString)
kindRank c = (cKind c, encode (cName c))

compareState :: State -> State -> Ordering
compareState a b =
  compare (sOrder a) (sOrder b)
    <> mconcat [compare (kindRank (acCand x)) (kindRank (acCand y)) <> (if acINL x && acINL y then compare (acOnIndex x) (acOnIndex y) else EQ) | (x, y) <- zip (sAccess a) (sAccess b)]
    <> mconcat [compare (stAlg x) (stAlg y) <> compare (stOns x) (stOns y) | (x, y) <- zip (sSteps a) (sSteps b)]

stateCost :: State -> Int64
stateCost = estCost . sEst

refresh :: Env -> IS.IntSet -> State -> State
refresh env tch st = st {sEst = fst (treeEstimate env tch st Nothing)}

-- | ON edges whose dependencies become complete when `after` joins.
newlyReady :: Env -> [Int] -> [Int] -> [Int]
newlyReady env before after =
  [ k
  | (k, e) <- zip [0 ..] (evEdges env)
  , Just on <- [eiOn e]
  , let deps = (k + 1) : maybe [] (mapMaybe (relationOf (evLeaves env))) (columnSlots on)
  , all (`elem` after) deps
  , not (all (`elem` before) deps)
  ]

expand :: Env -> IS.IntSet -> State -> [Int] -> [State]
expand env tch st allowed =
  sortBy compareState . concat $
    [ inlStates ++ ordinary
    | inner <- allowed
    , inner `notElem` sOrder st
    , let after = sOrder st ++ [inner]
          ons = newlyReady env (sOrder st) after
          leaf = evLeaves env !! inner
          sibling i = any (\o -> let l = evLeaves env !! o in i >= lOff l && i < lOff l + lWidth l) (sOrder st)
          inl =
            sortBy (comparing (\(c, k) -> (kindRank c, k)))
              ( [(c, k) | k <- ons, c <- inlCandidates env leaf sibling (eiOn (evEdges env !! k)) Nothing]
                  ++ [(c, -1) | c <- inlCandidates env leaf sibling Nothing (evResWhereFull env)]
              )
          inlStates = [refresh env tch (append st inner (Access c True k) (Step AlgINL ons [])) | (c, k) <- inl]
          hk = hashKeys env (sOrder st) inner ons
          ordinary =
            concat
              [ maybe [] (\ks -> [refresh env tch (append st inner (Access c False (-1)) (Step AlgHash ons ks))]) hk
                  ++ [refresh env tch (append st inner (Access c False (-1)) (Step AlgNested ons []))]
              | c <- lInventory leaf
              ]
    ]
  where
    append s inner acc step = s {sOrder = sOrder s ++ [inner], sAccess = sAccess s ++ [acc], sSteps = sSteps s ++ [step]}

evResWhereFull :: Env -> Maybe Expression
evResWhereFull env = case [c | l <- evLeaves env, c <- lPushed l] of
  _ -> evWhereAll env

-- | The WHERE an inner leaf's partial-index implication reads: the residual WHERE plus the
-- conjuncts pushed into that leaf's scan.
leafWhere :: Leaf -> Maybe Expression -> Maybe Expression
leafWhere l w = case catMaybes [w, lAccessPred l] of
  [] -> Nothing
  [x] -> Just x
  xs -> Just ((constExpr (vBool True)) {exNode = NChain (concatMap conjunctsOf xs), exFolded = Nothing})

evWhereAll :: Env -> Maybe Expression
evWhereAll = evResWhere

insertFrontier :: [State] -> State -> [State]
insertFrontier frontier cand =
  let c = stateCost cand
      r = eRows (sEst cand)
      lg = eLogical (sEst cand)
      dominatedBy p =
        let pc = stateCost p
            pr = eRows (sEst p)
            pl = eLogical (sEst p)
            weak = pc <= c && pr <= r && pl <= lg
            strict = pc < c || pr < r || pl < lg
         in (weak && strict) || (pc == c && pr == r && pl == lg && compareState p cand /= GT)
      dominates p =
        let pc = stateCost p
            pr = eRows (sEst p)
            pl = eLogical (sEst p)
         in c <= pc && r <= pr && lg <= pl && (c < pc || r < pr || lg < pl)
   in if any dominatedBy frontier then frontier else sortBy compareState ([p | p <- frontier, not (dominates p)] ++ [cand])

-- | Island segments of the authored chain (estimator.md §10.1).
segments :: Env -> [Either Int [Int]]
segments env = go 0
  where
    ls = evLeaves env
    n = length ls
    movable i = i == 0 || eiKind (evEdges env !! (i - 1)) `elem` ["inner", "cross"]
    go i
      | i >= n = []
      | isBaseLeaf (ls !! i) && movable i =
          let island = i : takeWhile (\j -> isBaseLeaf (ls !! j) && movable j && j > 0) [i + 1 .. n - 1]
              run = takeContig island
           in if length run >= 2 then Right run : go (i + length run) else Left i : go (i + 1)
      | otherwise = Left i : go (i + 1)
    takeContig (x : xs) = x : map snd (takeWhile (\(a, b) -> b == a + 1) (zip (x : xs) xs))
    takeContig [] = []

-- | The legacy fixed selector (planner.md §5.1) over one relation's inventory.
legacyCandidate :: [Candidate] -> Candidate
legacyCandidate cs =
  let first k = [c | c <- cs, cKind c == k]
      setReplaces = [c | c <- first AkPkSet, hasClip c]
      hasClip c = case cBound c of
        BPkSet _ _ clip -> not (null clip)
        BIndexSet _ _ _ clip -> not (null clip)
        BPkTuple {} -> True
        BIndexTuple {} -> True
        _ -> False
      btreeChoice = case first AkBtree of
        (b : _) -> case [s | s <- first AkIndexSet, cName s == cName b, hasClip s] of
          (s : _) -> [s]
          [] -> [b]
        [] -> []
      order = setReplaces ++ take 1 (first AkPk) ++ btreeChoice ++ take 1 (first AkGist) ++ take 1 (first AkGin) ++ take 1 (first AkPkSet) ++ take 1 (first AkIndexSet)
   in case order of
        (c : _) -> c
        [] -> case first AkFull of
          (c : _) -> c
          [] -> fullCandidate

-- | Choose the physical plan for the complete SELECT shape.
choose :: Env -> Shape -> Maybe [OrderKey] -> IS.IntSet -> Choice
choose env sh orderKeys tch =
  let ls = evLeaves env
      n = length ls
      legacyAccess o =
        let l = ls !! o
            inlRule
              | o > 0 && isBaseLeaf l && eiKind (evEdges env !! (o - 1)) `elem` ["inner", "cross", "left"] =
                  let sib i = i < lOff l
                      onE = eiOn (evEdges env !! (o - 1))
                      cands = inlCandidates env l sib onE (leafWhere l (evWhereAll env))
                      -- a LEFT JOIN's inner may use a partial index the WHERE implies only when its
                      -- predicate is NULL-rejecting: a NULL-extended row satisfies `tag IS NULL`, so
                      -- probing that index would drop real matches (indexes.md §9.3)
                      onOnly = [cName c | c <- inlCandidates env l sib onE Nothing]
                      partialOf c = case liBase (lIn l) of
                        Just t | Just nm <- candidateIndexName c -> listToMaybe [p | ix <- tblIndexes t, ixName ix == nm, Just (_, p) <- [ixPredicate ix]]
                        _ -> Nothing
                      leftOk c = case partialOf c of
                        Nothing -> True
                        Just p -> cName c `elem` onOnly || nullRejectingPredicate p
                      usable = if eiKind (evEdges env !! (o - 1)) == "left" then filter leftOk cands else cands
                   in case usable of
                        (c : _) -> Just c
                        [] -> Nothing
              | otherwise = Nothing
         in case inlRule of
              Just c -> Access c True (o - 1)
              Nothing -> Access (if isBaseLeaf l || isJust (liBase (lIn l)) then legacyCandidate (lInventory l) else fullCandidate) False (-1)
      -- A fixed edge keeps the prefix and the authored ON. When the
      -- staged rule finds a sibling probe, compare that exact probe with
      -- ordinary accesses over the same input (estimator.md §9.2, §10.1).
      fixedChoices p o =
        let acc = legacyAccess o
            edge = evEdges env !! (o - 1)
            ons = [o - 1 | isJust (eiOn edge)]
            append access alg ks = p {sOrder = sOrder p ++ [o], sAccess = sAccess p ++ [access],
                                      sSteps = sSteps p ++ [Step alg ons ks], sOrdered = False}
            stagedHash = if n == 2 && eiKind edge `elem` ["inner", "left"] && not (any (liLateral . lIn) ls)
                         then hashKeysStaged env [0] 1 ons else Nothing
            hk = hashKeys env (sOrder p) o ons
            ordinary = [append (Access c False (-1)) alg ks
                       | c <- lInventory (ls !! o)
                       , (alg, ks) <- [(AlgHash, keys) | Just keys <- [hk]] ++ [(AlgNested, [])]]
         in if acINL acc
              then append acc AlgINL [] : ordinary
              else [append acc (maybe AlgNested (const AlgHash) stagedHash) (fromMaybe [] stagedHash)]
      stepFixed Nothing o = refresh env tch (State [o] [legacyAccess o] [] emptyEst False)
      stepFixed (Just p) o = minimumBy (comparing stateCost <> compareState) (map (refresh env tch) (fixedChoices p o))
      fixedState = foldl (\p o -> stepFixed (Just p) o) (stepFixed Nothing 0) [1 .. n - 1]
      fixedPair =
        let drivers = case lInventory (head ls) of
              [] -> [fullCandidate]
              cs -> cs
         in pickMin (sortBy compareState (concat [fixedChoices (initial 0 c) 1 | c <- drivers]))
      allBaseInner = all isBaseLeaf ls && all (\e -> eiKind e `elem` ["inner", "cross"]) (evEdges env)
      selected
        | n == 2 && allBaseInner = twoRelation
        | n == 2 && acINL (legacyAccess 1) && not (liLateral (lIn (head ls))) = fixedPair
        | n >= 3 && any isIsland (segments env) = nway
        | otherwise = fixedState
      isIsland = either (const False) (const True)
      -- a WHERE contradiction estimates every candidate at zero, so the first enumerated wins
      contradicted = whereContradiction (evResWhere env)
      finalCost st =
        let pk = joinPkOrderedFor st
            (_, node) = treeEstimate env tch st (Just (sh, pk))
         in (if contradicted then 0 else estCost (enEst (pipelineAbove node sh (pk || False) (if pk then Nothing else topKFor OrdNone sh) False)), pk)
      -- §9.2: both orientations, every outer/inner access pair, hash/nested, and sibling INL
      twoRelation =
        let cands =
              sortBy compareState
                [ st
                | [o, i] <- [[0, 1], [1, 0]]
                , let hk = hashKeys env [o] i [0 | isJust (eiOn (evEdges env !! 0))]
                      onsI = [0 | isJust (eiOn (evEdges env !! 0))]
                      sib x = let l = ls !! o in x >= lOff l && x < lOff l + lWidth l
                , oc <- lInventory (ls !! o)
                , st <-
                    [ State [o, i] [Access oc False (-1), Access ic False (-1)] [Step alg onsI ks] emptyEst False
                    | ic <- lInventory (ls !! i)
                    , (alg, ks) <- maybe [] (\k -> [(AlgHash, k)]) hk ++ [(AlgNested, [])]
                    ]
                      ++ [ State [o, i] [Access oc False (-1), Access ic True 0] [Step AlgINL onsI []] emptyEst False
                         | ic <- inlCandidates env (ls !! i) sib (eiOn (evEdges env !! 0)) (leafWhere (ls !! i) (evWhereAll env))
                         ]
                ]
         in pickMin cands
      pickMin cands = case cands of
        [] -> fixedState
        _ -> snd (foldl1 (\a b -> if fst (fst b) < fst (fst a) then b else a) [(finalCost c, c) | c <- cands])
      -- §10: segments, DP per island through eight relations, greedy above
      nway =
        let segs = segments env
            run mprefix [] = mprefix
            run mprefix (Left o : rest) = run (Just (stepFixed mprefix o)) rest
            run mprefix (Right island : rest) = case searchIsland mprefix island of
              Just st -> run (Just st) rest
              Nothing -> Nothing
         in maybe fixedState id (run Nothing segs)
      initial o c = let st = refresh env tch (State [o] [Access c False (-1)] [] emptyEst False) in st {sOrdered = driverOrdered o c}
      driverOrdered o c =
        isNothing (shAgg sh) && not (shDistinct sh) && shOrderCount sh > 0 && isJust orderKeys && isJust (shLimit sh)
          && (cKind c == AkFull || cKind c == AkPk)
          && maybe False (\t -> pkOrder' t o == Just False) (liBase (lIn (ls !! o)))
      pkOrder' t o = case orderKeys of
        Just ks -> pkOrder t [(c - lOff (ls !! o), d, nf) | (c, d, nf) <- ks]
        Nothing -> Nothing
      searchIsland mprefix island
        | length island <= 8 =
            let firstStates = case mprefix of
                  Just p -> [p]
                  Nothing -> [initial o c | o <- island, c <- lInventory (ls !! o)]
                maskOf st = sum [shiftL 1 pos | (pos, o) <- zip [0 :: Int ..] island, o `elem` sOrder st] :: Int
                key st = (maskOf st, sOrdered st)
                start = foldl (\mp st -> M.insertWith (\_ old -> insertFrontier old st) (key st) [st] mp) M.empty firstStates
                sizes = [if isJust mprefix then 0 else 1 .. length island - 1]
                grow mp size =
                  foldl
                    ( \acc (k, sts) ->
                        if popCount' (fst k) /= size
                          then acc
                          else foldl (\a st -> foldl (\b c -> M.alter (Just . maybe [c] (`insertFrontier` c)) (key c) b) a (map (keepOrder st) (expand env tch st island))) acc sts
                    )
                    mp
                    [(k, v) | (k, v) <- M.toAscList mp]
                final = foldl grow start sizes
                full = (shiftL 1 (length island)) - 1
                completed = sortBy compareState (concat [M.findWithDefault [] (full, b) final | b <- [False, True]])
                scoreOf st = if length (sOrder st) == n then fst (finalCost st) else stateCost st
             in case completed of
                  [] -> Nothing
                  _ -> Just (snd (foldl1 (\a b -> if fst b < fst a then b else a) [(scoreOf st, st) | st <- completed]))
        | otherwise =
            let start = case mprefix of
                  Just p -> Just p
                  Nothing -> case sortBy (\a b -> compare (stateCost a) (stateCost b) <> compareState a b) [initial o c | o <- island, c <- lInventory (ls !! o)] of
                    (s : _) -> Just s
                    [] -> Nothing
                target = length island + maybe 0 (length . sOrder) mprefix
                loop st
                  | length (sOrder st) >= target = Just st
                  | otherwise = case sortBy (\a b -> compare (stateCost a) (stateCost b) <> compareState a b) (map (keepOrder st) (expand env tch st island)) of
                      (s : _) -> loop s
                      [] -> Nothing
             in start >>= loop
      keepOrder parent child = child {sOrdered = sOrdered parent && stepPreserves child}
      stepPreserves _ = True
      popCount' x = length (filter (== '1') (showBits x))
      showBits 0 = ""
      showBits x = (if x .&. 1 == 1 then '1' else '0') : showBits (x `div` 2)
      -- rule 7: join sort-elision (cost.md §3 "JOIN" top-N)
      joinPkOrderedFor st =
        let o = head (sOrder st)
            innerAcc = last (sAccess st)
            driverAcc = head (sAccess st)
         in n >= 2
              && allBaseInnerOf
              && isNothing (shAgg sh)
              && not (shDistinct sh)
              && shOrderCount sh > 0
              && isJust orderKeys
              && isJust (shLimit sh)
              && not (acINL driverAcc)
              && cKind (acCand driverAcc) `elem` [AkFull, AkPk]
              && (not (acINL innerAcc) || cKind (acCand innerAcc) `elem` [AkPk, AkBtree, AkGin, AkGist])
              && maybe False (\t -> length (fromMaybe [] orderKeys) <= length (tblPrimaryKey t) && pkOrder' t o == Just False) (liBase (lIn (ls !! o)))
      allBaseInnerOf = allBaseInner
      chosen = selected
      pkOrdered = joinPkOrderedFor chosen
      (_, rootNode) = treeEstimate env tch chosen (Just (sh, pkOrdered))
      node = if pkOrdered then rootNode {enDetail = enDetail rootNode ++ "; ordered: join pk ordered"} else rootNode
   in Choice node pkOrdered (execute env {evTouched = tch} chosen pkOrdered False) (\m -> execute env {evTouched = tch} chosen pkOrdered True m (\_ -> pure False))

-- Execution -------------------------------------------------------------------------------------------

type Partial = M.Map Int [Value]

assemble :: Env -> Partial -> [Value]
assemble env p = concat [fromMaybe (map (nullOf . bType) (liBindings (lIn l))) (M.lookup (lOrd l) p) | l <- evLeaves env]

-- | Produce a relation's rows (after its pushed filter) for one materialization or INL call.
produceLeaf :: Env -> Meter -> Leaf -> Access -> IO [[Value]]
produceLeaf env m l acc = atStage m (Just (evLeafProbes env !! lOrd l)) $ do
  rowsRef <- newIORef []
  let frame = evFrame env
      pushed = andChain (lPushed l)
      admit vals = do
        ok <- case pushed of
          Nothing -> pure True
          Just f -> do
            setFrame frame (assemble env (M.singleton (lOrd l) vals))
            v <- exRun f m
            pure (not (isNull v) && boolOf v)
        when ok $ modifyIORef' rowsRef (vals :)
  case liBase (lIn l) of
    Just t -> do
      entries <- runAccess m t (acCand acc)
      forM_ entries $ \e -> do
        chargeN m costStorageRowRead
        guard m
        vals <- decodeRow t e
        admit vals
    Nothing -> liRun (lIn l) m (\vals -> admit vals >> pure True)
  reverse <$> readIORef rowsRef

decodeRow :: Table -> Entry -> IO [Value]
decodeRow t e = do
  vs <- either (\err -> ioError (userError (show err))) pure (rowValues (eRow e))
  pure [v {vType = colType c} | (c, v) <- zip (tblColumns t) vs]

-- | Query-memory measures of the join's buffers (memory.md §3, §5.1): a relation row under its
-- relation's touched mask, a combined row under the whole plan's.
relBytes :: Env -> Leaf -> [Value] -> Int64
relBytes env l = rowBytesMasked [IS.member (lOff l + i) (evTouched env) | i <- [0 .. lWidth l - 1]]

combinedBytes :: Env -> [Value] -> Int64
combinedBytes env = rowBytesMasked [IS.member i (evTouched env) | i <- [0 .. evWidth env - 1]]

execute :: Env -> State -> Bool -> Bool -> Meter -> ([Value] -> IO Bool) -> IO ()
execute env st pkOrdered zeroWindow m sink = do
  let ls = evLeaves env
      frame = evFrame env
      n = length (sOrder st)
  stopRef <- newIORef False
  caller <- getStage m
  -- the driver
  firstRows <- produceLeaf env m (ls !! head (sOrder st)) (head (sAccess st))
  let mem = memActive m
      driverLeaf = ls !! head (sOrder st)
  when mem $ forM_ firstRows $ \r -> admitBytes m "join driver row" (relBytes env driverLeaf r)
  relHeld <- newIORef (if mem then sum (map (relBytes env driverLeaf) firstRows) else 0)
  let start = [M.singleton (head (sOrder st)) r | r <- firstRows]
      onPass ons p = case ons of
        [] -> pure True
        cs -> do
          setFrame frame (assemble env p)
          let go [] = pure True
              go (c : rest) = do
                v <- exRun c m
                if not (isNull v) && boolOf v then go rest else pure False
          go cs
      emitFinal p = do
        stop <- readIORef stopRef
        if stop
          then pure False
          else do
            c <- atStage m caller (sink (assemble env p))
            unless c (writeIORef stopRef True)
            pure c
  -- Independent inputs are materialized before any join runs. A
  -- lateral right side of RIGHT/FULL cannot read its left side (42P10).
  inputs <- forM (zip3 (tail (sOrder st)) (tail (sAccess st)) (sSteps st)) $ \(inner, access, step) -> do
    let leaf = ls !! inner
        kinds = [eiKind (evEdges env !! i) | i <- stOns step]
        outerKind = case [x | x <- kinds, x `elem` ["left", "right", "full"]] of
          (x : _) -> x
          [] -> "inner"
        perOuter = acINL access || (liLateral (lIn leaf) && outerKind `notElem` ["right", "full"])
    rows <- if perOuter then pure [] else produceLeaf env m leaf access
    when mem $ forM_ rows $ \r -> do
      let bytes = relBytes env leaf r
      admitBytes m "join relation row" bytes
      modifyIORef' relHeld (+ bytes)
    pure (inner, access, step, outerKind, perOuter, rows)
  let stepLoop acc [] = pure acc
      stepLoop acc ((k, (inner, access, step, outerKind, perOuter, innerRows)) : rest) = atStage m (Just (evStepProbes env !! k)) $ do
        let leaf = ls !! inner
            final = k == n - 1 && pkOrdered
            ons = [c | i <- stOns step, Just c <- [evResOn env !! i]]
        when (final && zeroWindow) $ writeIORef stopRef True
        out <- newIORef []
        let push p = if final then emitFinal p else do
              when mem $ admitBytes m "join combined row" (combinedBytes env (assemble env p))
              modifyIORef' out (p :)
              pure True
        matchedInner <- newIORef IS.empty
        hashTable <- case stAlg step of
          AlgHash -> Just <$> buildHash m (stKeys step) env inner innerRows
          _ -> pure Nothing
        -- the build table's entries (memory.md §6.2): one per build row with a non-NULL key
        hashHeld <- case (mem, stAlg step) of
          (True, AlgHash) -> do
            let l = ls !! inner
                bytes = sum [entryBytes ks | r <- innerRows, let ks = [r !! (right - lOff l) | (_, right, _) <- stKeys step], not (any isNull ks)]
            admitBytes m "hash build entries" bytes
            pure bytes
          _ -> pure 0
        let loopOuter [] = pure ()
            loopOuter (p : ps) = do
              stop <- readIORef stopRef
              unless stop $ do
                candidates <-
                  if perOuter
                    then do
                      setFrame frame (assemble env p)
                      rs <- produceLeaf env m leaf access
                      when mem $ forM_ rs $ \r -> admitBytes m "per-outer relation row" (relBytes env leaf r)
                      pure (zip [0 ..] rs)
                    else case hashTable of
                      Just ht -> probeHash m (stKeys step) env p ht
                      Nothing -> pure (zip [0 ..] innerRows)
                anyMatch <- newIORef False
                let loopInner [] = pure True
                    loopInner ((j, r) : rs) = do
                      let combined = M.insert inner r p
                      ok <- onPass ons combined
                      continue <-
                        if ok
                          then do
                            writeIORef anyMatch True
                            modifyIORef' matchedInner (IS.insert j)
                            push combined
                          else pure True
                      if continue then loopInner rs else pure False
                _ <- loopInner candidates
                am <- readIORef anyMatch
                when (not am && outerKind `elem` ["left", "full"]) $ () <$ push p
                -- a per-outer re-materialization is released after its left row (memory.md §5.3)
                when (mem && perOuter) $ releaseBytes m "per-outer relation rows" (sum [relBytes env leaf r | (_, r) <- candidates])
                loopOuter ps
        loopOuter acc
        when (outerKind `elem` ["right", "full"]) $ do
          ms <- readIORef matchedInner
          forM_ (zip [0 :: Int ..] innerRows) $ \(j, r) -> unless (IS.member j ms) $ () <$ push (M.singleton inner r)
        rows <- reverse <$> readIORef out
        -- the step's input (an earlier step's combined rows) and its build table, once its output
        -- is built
        when mem $ do
          when (k > 1) $ releaseBytes m "join step input" (sum (map (combinedBytes env . assemble env) acc))
          releaseBytes m "hash build entries" hashHeld
        stepLoop rows rest
  final <- stepLoop start (zip [1 ..] inputs)
  -- every materialized relation is released after the join phase; the output buffer once emitted
  when mem $ readIORef relHeld >>= releaseBytes m "join relations"
  if n == 1 || not pkOrdered
    then do
      let go [] = pure ()
          go (p : ps) = do
            c <- sink (assemble env p)
            when c (go ps)
      go final
      when (mem && n > 1) $ releaseBytes m "join output" (sum (map (combinedBytes env . assemble env) final))
    else pure ()

-- Hash join (cost.md §3 "Deterministic in-memory hash JOIN") -----------------------------------------

data HashTable = HashTable (M.Map Word64 [(B.ByteString, Int, [Value])])

fnv1a :: B.ByteString -> Word64
fnv1a = B.foldl' (\h b -> (h `xor` fromIntegral b) * 1099511628211) 14695981039346656037

-- | A key tuple's framed bytes, charging max(1, len) per component (and 1 for a NULL component).
keyTuple :: Meter -> Int64 -> [(Value, SqlType)] -> IO (Maybe B.ByteString)
keyTuple m unit parts = do
  encoded <- forM parts $ \(v, t) -> do
    guard m
    if isNull v
      then chargeN m unit >> pure Nothing
      else do
        k <- throwR (encodeKey v {vType = t})
        chargeN m (unit * fromIntegral (max 1 (B.length k)))
        pure (Just k)
  pure $ case sequence encoded of
    Nothing -> Nothing
    Just ks -> Just (B.concat [frame32 (B.length k) <> k | k <- ks])
  where
    frame32 len = B.pack [fromIntegral (len `div` (256 ^ i) `mod` 256) | i <- [3, 2, 1, 0 :: Int]]

buildHash :: Meter -> [(Int, Int, SqlType)] -> Env -> Int -> [[Value]] -> IO HashTable
buildHash m keys env inner rows = do
  let l = evLeaves env !! inner
  entries <- fmap catMaybes . forM (zip [0 ..] rows) $ \(pos, r) -> do
    k <- keyTuple m costHashBuild [(r !! (right - lOff l), t) | (_, right, t) <- keys]
    pure (fmap (\bytes -> (fnv1a bytes, (bytes, pos, r))) k)
  pure (HashTable (M.fromListWith (flip (++)) [(h, [e]) | (h, e) <- entries]))

probeHash :: Meter -> [(Int, Int, SqlType)] -> Env -> Partial -> HashTable -> IO [(Int, [Value])]
probeHash m keys env p (HashTable table) = do
  let row = assemble env p
  k <- keyTuple m costHashProbe [(row !! left, t) | (left, _, t) <- keys]
  case k of
    Nothing -> pure []
    Just bytes -> do
      let bucket = M.findWithDefault [] (fnv1a bytes) table
      fmap catMaybes . forM bucket $ \(eb, pos, r) -> do
        guard m
        chargeN m (costHashProbe * fromIntegral (max 1 (min (B.length eb) (B.length bytes))))
        pure (if eb == bytes then Just (pos, r) else Nothing)

_unusedJ :: (Maybe Int -> Bool, [Int] -> [Int], Int -> Int)
_unusedJ = (isNothing, sortOn id, id)
