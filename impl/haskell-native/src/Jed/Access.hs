-- | Base-relation access paths (spec/design/planner.md §5, cost.md §3 "bounded scan",
-- "index-bounded scan", "canonical interval sets"): the complete legal candidate inventory for one
-- table over its resolved access predicate, each candidate's estimate (estimator.md §8.1), and its
-- execution — an up-front page block followed by the admitted rows in the path's emission order.
-- Every path keeps the complete WHERE as its residual, so a bound only narrows the rows scanned.
module Jed.Access
  ( AccessKind (..)
  , partialImplied
  , Candidate (..)
  , Bound (..)
  , inventory
  , candidateSel
  , provablyEmpty
  , estimateCandidates
  , scanEstimate
  , runAccess
  , streamAccess
  , accessBlockOnly
  , walkIndex
  , indexEntryStorageKey
  , candidateDetail
  , candidateHasStorageOrder
  , candidateIndexName
  , fullCandidate
  , accessProvesEmpty
  , siblingSource
  , GinArm (..)
  ) where

import Control.Exception (SomeException, throwIO, try)
import Control.Monad (foldM, forM)
import System.IO.Unsafe (unsafePerformIO)
import Jed.Env (emptyEnvironment)
import Jed.Zone (utcZone)
import Control.Monad.State.Strict (State, evalState, get, put)
import qualified Data.ByteString as B
import qualified Data.Set as S
import Data.Int (Int64)
import Data.List (groupBy, intercalate, sortBy)
import Data.Maybe (catMaybes, fromMaybe, isJust, isNothing, mapMaybe)
import Data.Ord (comparing)
import Jed.Catalog
import Jed.Compare (compareValues)
import Jed.Casts (throwR)
import Jed.Decimal (Decimal (..), decFromInteger, decToIntegerExact)
import Jed.Encoding (corrupt, collateKey, encodeKey, encodeOrderedSlot, fixedWidth)
import Jed.Estimate
import Jed.Ast (Expr (..), LitKind (..), Name)
import Jed.Expr hiding (cName)
import qualified Jed.Expr as JE
import qualified Jed.Expr as E
import Jed.Gin
import Jed.Gist
import Jed.Gen.Costs
import Jed.Meter
import Jed.Render (renderValue)
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Tree
import Jed.Types
import Jed.Utf8 (encode)
import Jed.Value hiding (Interval)
import Jed.Zone (utcZone)
import Jed.Verbose (quoteExplain)

-- | The canonical access-path order (estimator.toml tie_break).
data AccessKind = AkPk | AkBtree | AkGist | AkGin | AkPkSet | AkIndexSet | AkFull
  deriving (Eq, Ord, Show)

-- | One normalized bound term: key <op> source.
data Term = Term {tOp :: String, tSrc :: Expression}

-- | A key element consumed by a bound.
data Member = Member
  { mName :: Name
  , mType :: SqlType
  , mDesc :: Bool
  , mNullsFirst :: Bool
  , mSlot :: Bool -- ^ an index slot (tagged, direction-aware) rather than a bare PK key
  , mEqs :: [Expression]
  , mTerms :: [Term] -- ^ range terms (for an equality member, kept only for contradictions)
  , mCol :: Maybe Int -- ^ the table column ordinal of a column key (its ANALYZE facts)
  , mColl :: String -- ^ the key column's collation: a collated key's probes are sort keys
  }

-- | A disjunct of an interval set: an AND of same-key terms, or `key = ANY(array)` whose points
-- those terms clip (cost.md §3 "OR / IN-list").
data Spec = Spec [Term] | SpecArray Expression [Term]

-- | One consumed member of a tuple interval set (cost.md §3 "Composite primary keys"): its set (the
-- first reducing OR/IN/ANY conjunct), its clip (every direct comparison on it), and whether it is a
-- point member (a direct equality, or a set of pure equalities / arrays) rather than the final one.
data TMember = TMember {tmMem :: Member, tmSpecs :: Maybe [Spec], tmClip :: [Term], tmPoint :: Bool}

data Bound
  = BPk [Member] (Maybe Member)
  | BPkTuple [TMember] Int Bool -- ^ consumed members, the PK's member count, every PK member fixed-width
  | BIndexTuple Index [TMember] Bool -- ^ more than the leading member consumed; every key fixed-width
  | BIndex Index [Member] (Maybe Member)
  | BIndexScan Index -- ^ a full partial-index scan (indexes.md §9.2)
  | BPkSet Member [Spec] [Term]
  | BIndexSet Index Member [Spec] [Term]
  | BGinMulti [(Index, GinArm)] -- ^ an OR whose arms resolve to several (index, key column) pairs (gin.md §6.3 BitmapOr)
  | BGin Index Bool [GinArm] -- ^ an OR of arms (one arm for a single accelerable conjunct), or with True the AND of key columns' arms (gin.md §4.4)
  | BGist Index [(GStrategy, SqlType, Expression)] -- ^ the index and, per key column in key order, its strategy, column type, query operand (gist.md §5/§6, §5.2)
  | BFull

-- | One GIN-accelerable conjunct (gin.md §6): its strategy, key position, and query operand.
data GinArm = GinArm {gaOp :: String, gaPos :: Int, gaElem :: SqlType, gaOperand :: Expression}

data Candidate = Candidate {cKind :: AccessKind, cName :: Name, cBound :: Bound, cSibling :: Bool, cOffset :: Int}

fullCandidate :: Candidate
fullCandidate = Candidate AkFull "" BFull False 0

candidateHasStorageOrder :: Candidate -> Bool
candidateHasStorageOrder c = cKind c `notElem` [AkBtree, AkIndexSet]

candidateIndexName :: Candidate -> Maybe Name
candidateIndexName c = if cKind c `elem` [AkBtree, AkIndexSet] then Just (cName c) else Nothing

-- Detection -------------------------------------------------------------------------------------

-- | A source constant for the scan: a literal, a bound parameter, an outer column, or (for an
-- index-nested-loop inner) a sibling relation's column.
constSource :: (Int -> Bool) -> SqlType -> Expression -> Bool
constSource sibling t e = case (exFolded e, exNode e) of
  -- a literal's own type decides (an integer literal against a decimal key is a promoted
  -- comparison: it does not bound, cost.md §3)
  (Just v, _) -> isNull v || familyMatch (vType v)
  (_, NParam _ _) -> True
  (_, NOuter x) -> promoted (exType x)
  (_, NColumn i) -> sibling i && promoted (exType e)
  _ -> False
  where
    -- a literal must be of the key's own family; a column source may be a promoted numeric
    familyMatch vt
      | isInteger t = isInteger vt
      | isFloat t = tKind vt == tKind t
      | otherwise = tKind vt == tKind t
    promoted vt
      | isInteger t || tKind t == KDecimal = isInteger vt || tKind vt == KDecimal
      | otherwise = tKind vt == tKind t

-- | A GIN query operand over earlier-sibling columns, outer columns, constants and parameters by
-- pure operations (gin.md §6, §6.1).
ginOperandOver :: (Int -> Bool) -> Expression -> Bool
ginOperandOver sibling q
  | isJust (exFolded q) = True
  | otherwise = case exNode q of
      NColumn i -> sibling i
      NOuter _ -> True
      NParam _ _ -> True
      NConst -> True
      NAdmitted k xs | k `notElem` ["case", "coalesce", "nullif"] -> all (ginOperandOver sibling) xs
      NCall _ xs@(_ : _) -> all (ginOperandOver sibling) xs
      _ -> exConstant q

-- | Whether a GIN operand reads a sibling column (an index-nested-loop source, rebuilt per outer row).
ginSiblingOperand :: Expression -> Bool
ginSiblingOperand q
  | isJust (exFolded q) = False
  | otherwise = case exNode q of
      NColumn _ -> True
      NAdmitted _ xs -> any ginSiblingOperand xs
      NCall _ xs -> any ginSiblingOperand xs
      _ -> False

siblingSource :: Expression -> Bool
siblingSource e = case exNode e of
  NColumn _ -> isNothing (exFolded e)
  _ -> False

flipOp :: String -> String
flipOp = \case
  "<" -> ">"
  "<=" -> ">="
  ">" -> "<"
  ">=" -> "<="
  o -> o

-- | Which operand is the key: a column (unfolded) or, for an expression key, an operand structurally
-- equal to the index's resolved key expression (indexes.md §5.1).
type KeyRef = Expression -> Bool

colRef :: Int -> KeyRef
colRef col x = case exNode x of
  NColumn i -> i == col && isNothing (exFolded x)
  _ -> False

boundTerm :: (Int -> Bool) -> KeyRef -> SqlType -> Expression -> Maybe Term
boundTerm sibling isCol t e = case exNode e of
  NCompare op x y
    | op `elem` ["=", "<", "<=", ">", ">="] && not promotedLiteral && not collationMismatch ->
        if isCol x && constSource sibling t y
          then Just (Term op y)
          else if isCol y && constSource sibling t x then Just (Term (flipOp op) x) else Nothing
  _ -> Nothing
  where
    -- a comparison under another collation than the key column's orders differently from the
    -- stored keys: no bound (collation.md §8)
    collationMismatch = case exNode e of
      NCompare _ x y ->
        let colColl z = fromMaybe "C" (JE.cName (exColl z))
            explicitOther a b = cStrength (exColl b) >= 2 && colColl b /= colColl a
         in (isCol x && explicitOther x y) || (isCol y && explicitOther y x)
      _ -> False
    -- an integer literal against a non-integer key is a promoted comparison: no bound (cost.md §3)
    promotedLiteral = not (isInteger t) && case exSyntax e of
      Just (Binary _ a b) -> integerLiteral a || integerLiteral b
      _ -> False
    integerLiteral sx = case sx of
      Lit LInteger _ -> True
      Unary "-" x -> integerLiteral x
      Unary "+" x -> integerLiteral x
      Paren x -> integerLiteral x
      _ -> False

-- | Walk an AND tree (never an OR) for bound terms on one column.
termsOn :: (Int -> Bool) -> KeyRef -> SqlType -> [Expression] -> [Term]
termsOn sibling col t = concatMap go
  where
    go e = case exNode e of
      NAnd l r -> go l ++ go r
      NChain cs -> concatMap go cs
      _ -> maybe [] pure (boundTerm sibling col t e)

keyable :: SqlType -> Bool
keyable t = tKind t `notElem` [KArray, KRange, KComposite, KRecord, KJson, KJsonb, KJsonpath, KUnknown]

-- | A maximal equality prefix plus an optional range member over key columns (cost.md §3).
prefixBound :: (Int -> Bool) -> [Expression] -> [(KeyRef, Member)] -> Maybe ([Member], Maybe Member)
prefixBound sibling cs = go []
  where
    go acc [] = finish acc Nothing
    go acc ((col, m) : rest)
      | not (keyable (mType m)) = finish acc Nothing
      | otherwise =
          let ts = termsOn sibling col (mType m) cs
              eqs = [tSrc x | x <- ts, tOp x == "="]
              rs = [x | x <- ts, tOp x /= "="]
           in if not (null eqs)
                then go (acc ++ [m {mEqs = eqs, mTerms = rs}]) rest
                else finish acc (if null rs then Nothing else Just m {mTerms = rs})
    finish acc rng = if null acc && isNothing rng then Nothing else Just (acc, rng)

pkMembers :: Int -> Table -> [(KeyRef, Member)]
pkMembers off t = [(colRef (off + c), Member (colName col) (colType col) False False False [] [] (Just c) (colCollation col)) | c <- tblPrimaryKey t, let col = tblColumns t !! c]

indexMembers :: Int -> Table -> Index -> Maybe [(KeyRef, Member)]
indexMembers off t ix
  | ixKind ix /= 0 = Nothing
  | otherwise = forM (zip [0 ..] (ixKeys ix)) $ \(i, k) ->
      if ikColumn k >= 0
        then Just (colRef (off + ikColumn k), Member (colName (tblColumns t !! ikColumn k)) (ikType k) (ikDesc k) (ikNullsFirst k) True [] [] (Just (ikColumn k)) (colCollation (tblColumns t !! ikColumn k)))
        else case drop i (ixKeyExprs ix) of
          (Just ke : _) -> Just (structEq ke, Member (maybe "?" fst (ikExpr k)) (ikType k) (ikDesc k) (ikNullsFirst k) True [] [] Nothing "C")
          _ -> Nothing

-- | The first OR/IN conjunct reducing to a pure same-key disjunction, and its clip.
intervalSet :: (Int -> Bool) -> [Expression] -> KeyRef -> SqlType -> Maybe ([Spec], [Term])
intervalSet sibling cs col t =
  case [(i, specs) | (i, c) <- zip [0 :: Int ..] cs, isDisjunction c, Just specs <- [reduce c]] of
    ((i, specs) : _) -> Just (specs, concat [termsOn sibling col t [c] | (j, c) <- zip [0 ..] cs, j /= i, isJust (boundTerm sibling col t c)])
    [] -> Nothing
  where
    isDisjunction c = case exNode c of
      NOr _ _ -> True
      NIn _ _ -> True
      NCall "=any" _ -> True
      NInSub {} -> True
      _ -> False
    anyArray e = case exNode e of
      NCall "=any" [x, arr] | isKey x && arraySource arr -> Just arr
      NInSub _ x arr | isKey x && subOk arr -> Just arr
      _ -> Nothing
    subOk arr = maybe False (\et -> tKind et == tKind t || (isInteger et && isInteger t) || (isInteger et && tKind t == KDecimal) || (tKind et == KDecimal && isInteger t)) (tElement (exType arr))
    isKey = col
    -- a constant array, an outer or sibling column, or (exact element type only) an ARRAY[…] of
    -- constant key sources
    arraySource arr = case (arrayOperand arr, exNode arr) of
      (ArrLiteral _, _) -> elemOk
      (ArrUnknown, _) -> elemOk
      -- bare literals and parameters take the key's type from context, so they count as exact
      (ArrCtor es, _) -> (exactElem || all bare es) && all (constSource sibling t) es
      (_, NColumn i) -> sibling i && elemOk
      _ -> False
      where
        exactElem = maybe False (\et -> tKind et == tKind t) (tElement (exType arr))
        bare x = case exNode x of
          NParam _ _ -> True
          NConst -> True
          _ -> False
        elemOk = maybe False (\et -> tKind et == tKind t || (isInteger et && isInteger t) || (isInteger et && tKind t == KDecimal) || (tKind et == KDecimal && isInteger t) || (isFloat et && isFloat t)) (tElement (exType arr))
    reduce e = case exNode e of
      NOr l r -> (++) <$> reduce l <*> reduce r
      NIn _ comps -> concat <$> mapM reduce comps
      _ | Just arr <- anyArray e -> Just [SpecArray arr []]
      -- a leaf is an AND of same-key comparisons and at most one `= ANY` array they clip
      _ -> do
        parts <- leaf e
        let ts = [x | Left x <- parts]
            arrs = [x | Right x <- parts]
        case arrs of
          [] -> if null ts then Nothing else Just [Spec ts]
          [a1] -> Just [SpecArray a1 ts]
          _ -> Nothing
    leaf e = case exNode e of
      NAnd l r -> (++) <$> leaf l <*> leaf r
      NChain xs -> concat <$> mapM leaf xs
      _ -> case boundTerm sibling col t e of
        Just x -> Just [Left x]
        Nothing -> (\a1 -> [Right a1]) <$> anyArray e

-- | The tuple-set member walk (cost.md §3 "Composite primary keys"): members in key order, each with
-- its set and clip; a point member continues, the first other member with a set or clip is the final
-- one. The flag reports that some consumed member has a set (the candidate's existence).
walkTuple :: (Int -> Bool) -> [Expression] -> [(KeyRef, Member)] -> ([TMember], Bool)
walkTuple sibling cs = go []
  where
    go acc [] = done acc
    go acc ((col, m) : rest)
      | not (keyable (mType m)) = done acc
      | otherwise =
          let t = mType m
              (specs, clip) = case intervalSet sibling cs col t of
                Just (sp, c) -> (Just sp, c)
                Nothing -> (Nothing, termsOn sibling col t cs)
              tm = TMember m specs clip False
           in if any ((== "=") . tOp) clip || maybe False pointSpecs specs
                then go (acc ++ [tm {tmPoint = True}]) rest
                else done (if isJust specs || not (null clip) then acc ++ [tm] else acc)
    done acc = (acc, any (isJust . tmSpecs) acc)
    pointSpecs = all $ \sp -> case sp of
      SpecArray _ _ -> True
      Spec ts -> not (null ts) && all ((== "=") . tOp) ts

maxKeySetProbes :: Int
maxKeySetProbes = 65536

tupleSibling :: [TMember] -> Bool
tupleSibling tms = any siblingSource (concat [map tSrc (tmClip tm) ++ maybe [] specSources (tmSpecs tm) | tm <- tms])
  where
    specSources specs = map tSrc (concat [ts | Spec ts <- specs] ++ concat [ts | SpecArray _ ts <- specs]) ++ [a | SpecArray a _ <- specs]

-- | Whether a partial index's predicate is implied by the WHERE (indexes.md §9.1): every top-level
-- predicate conjunct appears among the WHERE's conjuncts.
partialImplied :: [Expression] -> Maybe Expression -> Bool
partialImplied _ Nothing = True
partialImplied cs (Just p) = evalState (conj cs p) proverBudget

-- | The implication prover (indexes.md §9.1): conj / clause / atom, each call one step of a 10,000
-- budget (an exhausted budget answers false), every procedure short-circuiting left to right.
proverBudget :: Int
proverBudget = 10000

type Prove = State Int

stepP :: Prove Bool
stepP = do
  n <- get
  if n <= 0 then pure False else put (n - 1) >> pure True

orM, andM :: Prove Bool -> Prove Bool -> Prove Bool
orM a b = a >>= \x -> if x then pure True else b
andM a b = a >>= \x -> if x then b else pure False

anyM :: [Prove Bool] -> Prove Bool
anyM = foldr orM (pure False)

allM :: [Prove Bool] -> Prove Bool
allM = foldr andM (pure True)

-- | A predicate's AND / OR shape (IN is its OR of equalities, BETWEEN its AND).
andParts, orParts :: Expression -> Maybe (Expression, Expression)
andParts e = case exNode e of
  NAnd l r -> Just (l, r)
  NChain (x : xs@(_ : _)) -> Just (x, e {exNode = NChain xs})
  NChain [x] -> andParts x
  _ -> Nothing
orParts e = case exNode e of
  NOr l r -> Just (l, r)
  NIn subj (c : cs@(_ : _)) -> Just (c, e {exNode = NIn subj cs})
  NIn _ [c] -> orParts c
  _ -> Nothing

-- | A one-element IN or AND chain is its element.
normP :: Expression -> Expression
normP e = case exNode e of
  NIn _ [c] -> normP c
  NChain [c] -> normP c
  _ -> e

conj :: [Expression] -> Expression -> Prove Bool
conj ws p0 = let p = normP p0 in stepP `andM` case andParts p of
  Just (a, b) -> conj ws a `andM` conj ws b
  Nothing -> anyM [clause w p | w <- ws] `orM` case orParts p of
    Just (a, b) -> conj ws a `orM` conj ws b
    Nothing -> maybe (pure False) (conjN ws) (notOf p)

-- | conj⁻: the WHERE makes q FALSE (indexes.md §9.1 step 2).
conjN :: [Expression] -> Expression -> Prove Bool
conjN ws q0 = let q = normP q0 in stepP `andM` case orParts q of
  Just (a, b) -> conjN ws a `andM` conjN ws b
  Nothing -> anyM [clauseN w q | w <- ws] `orM` case andParts q of
    Just (a, b) -> conjN ws a `orM` conjN ws b
    Nothing -> maybe (pure False) (conj ws) (notOf q)

notOf :: Expression -> Maybe Expression
notOf e = case exNode e of
  NAdmitted "not" [x] -> Just x
  _ -> Nothing

-- | clause⁻(w, q): w makes q FALSE (step 5).
clauseN :: Expression -> Expression -> Prove Bool
clauseN w0 q0 = let w = normP w0; q = normP q0 in stepP `andM` case (orParts q, andParts q) of
  (Just (a, b), _) -> clauseN w a `andM` clauseN w b
  (_, Just (a, b)) -> clauseN w a `orM` clauseN w b
  _ -> case (andParts w, orParts w) of
    (Just (a, b), _) -> clauseN a q `orM` clauseN b q
    (_, Just (a, b)) -> clauseN a q `andM` clauseN b q
    _
      | maybe False (`structEq` q) (notOf w) -> pure True
      | nullPair w q || nullPair q w -> pure True
      | otherwise -> case anyPremise w of
          Just (x, elems, coll) -> if null [() | Just _ <- elems] then pure False else allM [atomN (x, "=", c, coll) q | Just c <- elems]
          Nothing -> maybe (pure False) (clause w) (notOf q) `orM` maybe (pure False) (`atomN` q) (compAtom w)
  where
    nullPair a b = case (exNode a, exNode b) of
      (NAdmitted "isnull" [x], NAdmitted "isnotnull" [y]) -> structEq x y
      _ -> False

-- | atom⁻(x op c, q): the comparison makes q FALSE (step 6, the refutation table).
atomN :: (Expression, String, Value, Coll) -> Expression -> Prove Bool
atomN a@(x, op1, c1, coll1) q0 = let q = normP q0 in stepP `andM` case (orParts q, andParts q) of
  (Just (l, r), _) -> atomN a l `andM` atomN a r
  (_, Just (l, r)) -> atomN a l `orM` atomN a r
  _ -> case exNode q of
    NAdmitted "isnull" [y] -> pure (structEq x y)
    _ -> case notOf q of
      Just r | isNothing (compAtom q) -> atom a r
      _ -> pure $ case compAtom q of
        Just (y, op2, c2, coll2)
          | structEq x y, Just o <- orderConsts c1 c2, not (ordering op1 || ordering op2) || (plainColl coll1 && plainColl coll2) ->
              refute op1 op2 o
        _ -> False

clause :: Expression -> Expression -> Prove Bool
clause w0 p0 = clause' (normP w0) (normP p0)

clause' :: Expression -> Expression -> Prove Bool
clause' w p = stepP `andM` (if structEq w p then pure True else rest)
  where
    rest = case (andParts p, orParts w, andParts w) of
      (Just (a, b), _, _) -> clause w a `andM` clause w b
      (_, Just (a, b), _) -> clause a p `andM` clause b p
      (_, _, Just (a, b)) -> clause a p `orM` clause b p
      _ -> case anyPremise w of
        Just (x, elems, coll) -> if null [() | Just _ <- elems] then pure False else allM [atom (x, "=", c, coll) p | Just c <- elems]
        Nothing -> (case orParts p of
          Just (a, b) -> clause w a `orM` clause w b
          Nothing -> pure False) `orM` (case notOf p of
          Just q | isNothing (compAtom p) -> clauseN w q
          _ -> pure False) `orM` maybe (pure False) (`atom` p) (compAtom w)

-- | `x = ANY(array)` over a constant array or a one-dimensional ARRAY[…] of at most 100 elements,
-- each NULL or a prover constant: its subject, elements (Nothing = NULL) and collation.
anyPremise :: Expression -> Maybe (Expression, [Maybe Value], Coll)
anyPremise w = case exNode w of
  NCall "=any" [x, arr] -> do
    elems <- case arrayOperand arr of
      ArrCtor es -> mapM elemOf es
      ArrLiteral v | not (isNull v) && length (arrDims (arrOf v)) <= 1 -> mapM (\e -> if isNull e then Just Nothing else if proverFamily e then Just (Just e) else Nothing) (arrElems (arrOf v))
      _ -> Nothing
    if length elems > 100 then Nothing else Just (x, elems, exColl w)
  _ -> Nothing
  where
    elemOf e = case proverConst e of
      Just v -> Just (Just v)
      Nothing -> case exFolded e of
        Just v | isNull v -> Just Nothing
        _ -> case exNode e of
          NParam _ v | isNull v && not (isUnboundParam v) -> Just Nothing
          _ -> Nothing

paramOf :: Expression -> Maybe Int
paramOf e = case exNode e of
  NParam i _ -> Just i
  _ -> Nothing

-- | A prover constant: a non-NULL literal of an ordered constant family (not a cast or parameter).
proverConst :: Expression -> Maybe Value
proverConst e = case (exNode e, exFolded e) of
  (NConst, Just v) | not (isNull v) && proverFamily v -> Just v
  -- a bound parameter reads as the literal its value is (indexes.md §9.1 "Parameters")
  (NParam _ v, _) | not (isNull v) && proverFamily v -> Just v
  _ -> Nothing

proverFamily :: Value -> Bool
proverFamily v = isInteger (vType v) || tKind (vType v) `elem` [KText, KDecimal, KDate, KTimestamp, KTimestamptz, KTime, KBool, KUuid] || classOrdered (vType v)
  where
    -- a host type ordered by its class (a custom key or no order takes no byte comparison, host-types.md §2.3)
    classOrdered t = tKind t == KHost && maybe False ((== 0) . hiComparable) (tHost t)

-- | A comparison atom (indexes.md §9.1), normalized to `x op c` (the right side tried first): a
-- comparison with a prover constant, NOT of one (its operator negated), a bare boolean column
-- (`x = true`) and NOT of one (`x = false`).
compAtom :: Expression -> Maybe (Expression, String, Value, Coll)
compAtom e = case exNode e of
  NCompare op x y
    | op `elem` ["=", "<>", "<", "<=", ">", ">="] -> case (proverConst y, proverConst x) of
        (Just c, _) -> Just (x, op, c, exColl e)
        (_, Just c) -> Just (y, flipOp op, c, exColl e)
        _ -> Nothing
  NColumn _ | tKind (exType e) == KBool && isNothing (exFolded e) -> Just (e, "=", vBool True, collNone)
  NAdmitted "not" [x] -> case exNode x of
    NColumn _ | tKind (exType x) == KBool && isNothing (exFolded x) -> Just (x, "=", vBool False, collNone)
    NCompare {} -> (\(y, op, c, cl) -> (y, negOp op, c, cl)) <$> compAtom x
    _ -> Nothing
  _ -> Nothing
  where
    negOp o = case o of
      "=" -> "<>"
      "<>" -> "="
      "<" -> ">="
      ">=" -> "<"
      ">" -> "<="
      "<=" -> ">"
      _ -> o

ordering :: String -> Bool
ordering o = o `elem` ["<", "<=", ">", ">="]

plainColl :: Coll -> Bool
plainColl c = maybe True (== "C") (E.cName c)

-- | The order of two prover constants of one family, or an integer against a decimal by value.
orderConsts :: Value -> Value -> Maybe Ordering
orderConsts u v
  | isInteger (vType u) && isInteger (vType v) = Just (compareValues u v)
  | isInteger (vType u) && tKind (vType v) == KDecimal = Just (compare (decFromInteger (toInteger (intOf u))) (decOf v))
  | tKind (vType u) == KDecimal && isInteger (vType v) = Just (compare (decOf u) (decFromInteger (toInteger (intOf v))))
  | tKind (vType u) == tKind (vType v) = Just (compareValues u v)
  | otherwise = Nothing

-- | PostgreSQL's BT_refute_table: `x op1 c1` makes `x op2 c2` FALSE given c1 vs c2.
refute :: String -> String -> Ordering -> Bool
refute op1 op2 o = case op1 of
  "=" -> not (implic "=" op2 o)
  "<" -> op2 `elem` ["=", ">=", ">"] && o /= GT
  "<=" -> (op2 `elem` ["=", ">="] && o == LT) || (op2 == ">" && o /= GT)
  ">" -> op2 `elem` ["<", "<=", "="] && o /= LT
  ">=" -> (op2 `elem` ["<=", "="] && o == GT) || (op2 == "<" && o /= LT)
  "<>" -> op2 == "=" && o == EQ
  _ -> False

atom :: (Expression, String, Value, Coll) -> Expression -> Prove Bool
atom a@(x, op1, c1, coll1) p0 = let p = normP p0 in stepP `andM` case (andParts p, orParts p) of
  (Just (l, r), _) -> atom a l `andM` atom a r
  (_, Just (l, r)) -> atom a l `orM` atom a r
  _ -> case exNode p of
    NAdmitted "isnotnull" [y] -> pure (structEq x y)
    _ -> case notOf p of
      Just q | isNothing (compAtom p) -> atomN a q
      _ -> pure $ case compAtom p of
        Just (y, op2, c2, coll2)
          | structEq x y, Just o <- orderConsts c1 c2, not (ordering op1 || ordering op2) || (plainColl coll1 && plainColl coll2) ->
              implic op1 op2 o
        _ -> False

-- | PostgreSQL's BT_implic_table: `x op1 c1` implies `x op2 c2` given c1 vs c2.
implic :: String -> String -> Ordering -> Bool
implic op1 op2 o = case op1 of
  "=" -> case op2 of
    "=" -> o == EQ
    "<>" -> o /= EQ
    "<" -> o == LT
    "<=" -> o /= GT
    ">" -> o == GT
    ">=" -> o /= LT
    _ -> False
  "<" -> op2 `elem` ["<", "<=", "<>"] && o /= GT
  "<=" -> (op2 `elem` ["<", "<>"] && o == LT) || (op2 == "<=" && o /= GT)
  ">" -> op2 `elem` [">", ">=", "<>"] && o /= LT
  ">=" -> (op2 `elem` [">", "<>"] && o == GT) || (op2 == ">=" && o /= LT)
  "<>" -> op2 == "<>" && o == EQ
  _ -> False

-- | The complete candidate inventory in canonical order (planner.md §5.1). Index predicates are
-- supplied already resolved against the table's columns.
inventory :: Int -> Table -> [(Index, Maybe Expression)] -> Bool -> (Int -> Bool) -> Maybe Expression -> [Candidate]
inventory off t ixPreds single sibling wh = case wh of
  Nothing -> [fullCandidate {cOffset = off}]
  Just w ->
    let cs = conjunctsOf w
        sib = any siblingSource
        pk = case prefixBound sibling cs (pkMembers off t) of
          Just (eqs, rng) | not (null (tblPrimaryKey t)) -> [Candidate AkPk "" (BPk eqs rng) (usesSibling eqs rng) off]
          _ -> []
        eligible = [(ix, ms) | (ix, p) <- ixPreds, partialImplied cs p, Just ms <- [indexMembers off t ix]]
        btree = [Candidate AkBtree (ixName ix) (BIndex ix eqs rng) (usesSibling eqs rng) off | (ix, ms) <- eligible, Just (eqs, rng) <- [prefixBound sibling cs ms]]
        partialScans =
          [ Candidate AkBtree (ixName ix) (BIndexScan ix) False off
          | single
          , (ix, p) <- ixPreds
          , isJust p
          , partialImplied cs p
          , ixKind ix == 0
          , ixName ix `notElem` map cName btree
          ]
        pkTuple = case pkMembers off t of
          ms@(_ : _ : _) -> case walkTuple sibling cs ms of
            (tms, True) -> [Candidate AkPkSet "" (BPkTuple tms (length ms) (all (fixedWidthType . mType . snd) ms)) (tupleSibling tms) off]
            _ -> []
          _ -> []
        pkSet = case tblPrimaryKey t of
          [c] | keyable (colType (tblColumns t !! c)) -> case intervalSet sibling cs (colRef (off + c)) (colType (tblColumns t !! c)) of
            Just (specs, clip) -> [Candidate AkPkSet "" (BPkSet (snd (head (pkMembers off t))) specs clip) (specsSibling specs clip) off]
            Nothing -> []
          _ -> []
        ixSets = [c | (ix, ms) <- eligible, Just c <- [indexSet ix ms]]
        -- a multi-column index walks its key columns as a tuple set; consuming only the leading
        -- column is the leading-column interval set (cost.md §3 "Multi-column secondary indexes")
        indexSet ix ms = case walkTuple sibling cs ms of
          ([tm], True) -> Just (Candidate AkIndexSet (ixName ix) (BIndexSet ix (tmMem tm) (fromMaybe [] (tmSpecs tm)) (tmClip tm)) (tupleSibling [tm]) off)
          (tms, True)
            | suffixOk tms ms -> Just (Candidate AkIndexSet (ixName ix) (BIndexTuple ix tms (all (fixedWidthType . mType . snd) ms)) (tupleSibling tms) off)
          _ -> Nothing
        -- every key column from the first later member that may go unconsumed or is a range must be
        -- steppable by its self-delimiting slot rule
        suffixOk tms ms =
          let tpos = case [i | (i, tm) <- zip [1 ..] (drop 1 tms), isJust (tmSpecs tm) || not (tmPoint tm)] of
                (i : _) -> i
                [] -> length tms
           in all (keyable . mType . snd) (drop tpos ms)
        usesSibling eqs rng = sib (concatMap mEqs eqs) || maybe False (sib . map tSrc . mTerms) rng
        specsSibling specs clip = sib (map tSrc (clip ++ concat [ts | Spec ts <- specs]) ++ [a | SpecArray a _ <- specs])
        gin =
          [ Candidate AkGin (ixName ix) (BGin ix conj arms) (any (ginSiblingOperand . gaOperand) arms) off
          | (ix, p) <- ixPreds
          , ixKind ix == 1
          , partialImplied cs p
          , Just (conj, arms) <- [ginBound sibling off t ix cs]
          ]
        -- with no other GIN candidate, the first OR whose every disjunct resolves to an (index, key
        -- column) is a multi-arm bound (gin.md §6.3)
        ginIndexes = [ix | (ix, p) <- ixPreds, ixKind ix == 1, partialImplied cs p]
        ginMulti =
          [ Candidate AkGin (intercalate ", " (distinctNames pairs)) (BGinMulti pairs) False off
          | null gin
          , Just pairs <- [ginMultiBound off t ginIndexes cs]
          ]
        distinctNames pairs = foldl (\acc (ix, _) -> if ixName ix `elem` acc then acc else acc ++ [ixName ix]) [] pairs
        -- a GiST bound constrains every key column (a row has an entry only when all are non-NULL,
        -- gist.md §5.2); a partial index needs its predicate implied (§5.1); a sibling operand
        -- stays single-column (§6.1)
        gist =
          [ Candidate AkGist (ixName ix) (BGist ix comps) (any (\(_, _, q) -> siblingSource q) comps) off
          | (ix, p) <- ixPreds
          , ixKind ix == 2
          , partialImplied cs p
          , let keys = ixKeys ix
          , not (null keys)
          , let sib = if length keys > 1 then const False else sibling
                component (i, k) = do
                  key <- if ikColumn k >= 0
                    then Just (colRef (off + ikColumn k))
                    else case drop i (ixKeyExprs ix) of
                      (Just e : _) -> Just (structEq e)
                      _ -> Nothing
                  (strat, q) <- gistBound sib key (ikType k) cs
                  pure (strat, ikType k, q)
          , Just comps <- [mapM component (zip [0 ..] keys)]
          ]
     in sortCandidates (pk ++ btree ++ partialScans ++ gist ++ gin ++ ginMulti ++ pkSet ++ pkTuple ++ ixSets) ++ [fullCandidate {cOffset = off}]

-- | The first AND-chain conjunct a GiST index on the column accelerates (gist.md §5/§6): range_ops
-- `col && Q` (either side) or `col @> Q` (the column the container, Q a range); the scalar `=`
-- opclass `col = Q`. Q is constant (or a bare earlier sibling column, §6.1).
gistBound :: (Int -> Bool) -> KeyRef -> SqlType -> [Expression] -> Maybe (GStrategy, Expression)
gistBound sibling isCol ct cs = firstJust (map one (concatMap andLeaves cs))
  where
    andLeaves e = case exNode e of
      NAnd l r -> andLeaves l ++ andLeaves r
      NChain xs -> concatMap andLeaves xs
      _ -> [e]
    operand q = rowIndependent q || (case exNode q of NColumn i -> sibling i && isNothing (exFolded q); _ -> False)
    isRangeQ q = tKind (exType q) == KRange
    one e
      | tKind ct == KRange = case exNode e of
          NCall "&&" [x, q] | isCol x && operand q && isRangeQ q -> Just (GOverlaps, q)
          NCall "&&" [q, x] | isCol x && operand q && isRangeQ q -> Just (GOverlaps, q)
          NCall "@>" [x, q] | isCol x && operand q && isRangeQ q -> Just (GContains, q)
          NCall "<@" [q, x] | isCol x && operand q && isRangeQ q -> Just (GContains, q)
          _ -> Nothing
      -- a host opclass: `col SYMBOL q` resolved to one of its operators, col uncast (host-types.md §7.2)
      | Just g <- hostInfo ct >>= hiGist = case exNode e of
          NCall n [x, q] | take 5 n == "host:", Just sym <- lookup (drop 5 n) (grOperators g), isCol x, rowIndependent q -> Just (GHostOp sym, q)
          _ -> Nothing
      | otherwise = case exNode e of
          NCompare "=" x q | isCol x && operand q -> Just (GEqual, q)
          NCompare "=" q x | isCol x && operand q -> Just (GEqual, q)
          _ -> Nothing

-- | The GIN bound of an index (gin.md §4.4, §6, §6.3): the first key column, in key order, with an
-- accelerable conjunct; failing any, the first with an OR whose every disjunct holds one.
ginBound :: (Int -> Bool) -> Int -> Table -> Index -> [Expression] -> Maybe (Bool, [GinArm])
ginBound sibling off t ix cs =
  case [a | (pos, k) <- keys, Just a <- [firstJust (map (ginArm sibling off t pos k) flat)]] of
    -- two or more key columns: one combined gather of their AND (gin.md §4.4); a sibling operand
    -- tries each column alone
    as@(a : _ : _) | not (any (ginSiblingOperand . gaOperand) as) -> Just (True, as)
    (a : _) -> Just (False, [a])
    [] -> case [arms | (pos, k) <- keys, Just arms <- [firstJust [disjunction pos k c | c <- flat, isOr c]]] of
      (arms : _) -> Just (False, arms)
      [] -> Nothing
  where
    keys = zip [0 ..] (ixKeys ix)
    flat = concatMap andLeaves cs
    andLeaves e = case exNode e of
      NAnd l r -> andLeaves l ++ andLeaves r
      NChain xs -> concatMap andLeaves xs
      _ -> [e]
    isOr e = case exNode e of
      NOr _ _ -> True
      NIn _ _ -> True
      _ -> False
    orLeaves e = case exNode e of
      NOr l r -> orLeaves l ++ orLeaves r
      NIn _ comps -> comps
      _ -> [e]
    disjunction pos k c = mapM (\d -> firstJust (map (ginArm sibling off t pos k) (andLeaves d))) (orLeaves c)

-- | The multi-arm GIN bound (gin.md §6.3): the first OR conjunct whose every disjunct, flattened
-- left to right, resolves to the first (index, key column) accepting it — indexes in name byte
-- order, key columns in key order — over constant operands only.
ginMultiBound :: Int -> Table -> [Index] -> [Expression] -> Maybe [(Index, GinArm)]
ginMultiBound off t ixs cs = firstJust [mapM resolveArm (orLeaves c) | c <- flat, isOr c]
  where
    ordered = sortBy (comparing (encode . ixName)) ixs
    flat = concatMap andLeaves cs
    andLeaves e = case exNode e of
      NAnd l r -> andLeaves l ++ andLeaves r
      NChain xs -> concatMap andLeaves xs
      _ -> [e]
    isOr e = case exNode e of
      NOr _ _ -> True
      NIn _ _ -> True
      _ -> False
    orLeaves e = case exNode e of
      NOr l r -> orLeaves l ++ orLeaves r
      NIn _ comps -> comps
      _ -> [e]
    resolveArm d = firstJust [fmap ((,) ix) (firstJust (map (ginArm (const False) off t pos k) (andLeaves d))) | ix <- ordered, (pos, k) <- zip [0 ..] (ixKeys ix)]

firstJust :: [Maybe a] -> Maybe a
firstJust xs = case [x | Just x <- xs] of
  (x : _) -> Just x
  [] -> Nothing

-- | A conjunct accelerable on one array key column with a constant (or bare sibling) operand.
ginArm :: (Int -> Bool) -> Int -> Table -> Int -> IndexKey -> Expression -> Maybe GinArm
ginArm sibling off t pos k e
  | tKind ct == KJsonb = case exNode e of
      -- jsonb_ops (gin.md §2.1): @> / <@ containment and the key-existence operators
      NCall "@>" [x, q] | isCol x && operand q -> Just (GinArm "@>" pos ct q)
      NCall "<@" [q, x] | isCol x && operand q -> Just (GinArm "@>" pos ct q)
      NCall o [x, q] | o `elem` ["?", "?|", "?&", "@?", "@@"], isCol x && operand q -> Just (GinArm o pos ct q)
      _ -> Nothing
  | tKind ct /= KArray = Nothing
  | otherwise = case exNode e of
      NCall "@>" [x, q] | isCol x && operand q -> arm "@>" q
      NCall "<@" [q, x] | isCol x && operand q -> arm "@>" q
      NCall "<@" [x, q] | isCol x && operand q -> arm "<@" q
      NCall "@>" [q, x] | isCol x && operand q -> arm "<@" q
      NCall "&&" [x, q] | isCol x && operand q -> arm "&&" q
      NCall "=any" [c, x] | isCol x && operand c -> arm "=any" c
      NCompare "=" x q | isCol x && operand q && tKind (exType q) == KArray -> arm "=" q
      NCompare "=" q x | isCol x && operand q && tKind (exType q) == KArray -> arm "=" q
      _ -> Nothing
  where
    ct = colType (tblColumns t !! ikColumn k)
    arm op q = Just (GinArm op pos ct q)
    isCol x = case exNode x of
      NColumn i -> i == off + ikColumn k && isNothing (exFolded x)
      _ -> False
    -- a constant, or one reading outer columns (fixed per execution, gin.md §6) or earlier siblings
    -- (per outer row, §6.1): pure operations over those, never the relation's own column
    operand q = rowIndependent q || ginOperandOver sibling q

-- | Built only from literals and parameters (gin.md §6 "constant").
rowIndependent :: Expression -> Bool
rowIndependent q = isJust (exFolded q) || exConstant q || case exNode q of
  NParam _ _ -> True
  NConst -> True
  NAdmitted _ xs -> all rowIndependent xs
  NCall _ xs@(_ : _) -> all rowIndependent xs
  _ -> False

sortCandidates :: [Candidate] -> [Candidate]
sortCandidates = sortBy (comparing (\c -> (cKind c, encode (cName c))))

-- Estimates -------------------------------------------------------------------------------------

intMin, intMax :: SqlType -> Integer
intMin t = case tKind t of
  KI16 -> -32768
  KI32 -> -2147483648
  _ -> toInteger (minBound :: Int64)
intMax t = case tKind t of
  KI16 -> 32767
  KI32 -> 2147483647
  _ -> toInteger (maxBound :: Int64)

-- | Equality sources that can never match: a NULL, an out-of-range integer, or two literals that
-- disagree.
eqImpossible :: Member -> Bool
eqImpossible m = or [impossible s || any (\p -> boundsContradict "=" p "=" s) (take i (mEqs m)) | (i, s) <- zip [0 ..] (mEqs m)]
  where
    impossible s = estIsNull s || outOfRange s
    outOfRange s = case literalValueOf s of
      Just v | isInteger (mType m), isInteger (vType v), not (isNull v) -> let n = toInteger (intOf v) in n < intMin (mType m) || n > intMax (mType m)
      _ -> False

rangeTermsSel :: SqlType -> [Term] -> Sel
rangeTermsSel t ts
  | null ts = SAll
  | otherwise = go [] ts False False False
  where
    go _ [] hasEq hasLo hasHi
      | hasEq = SFrac fracEquality
      | hasLo && hasHi = SFrac fracPairedRange
      | otherwise = SFrac fracInequality
    go prior (x : rest) hasEq hasLo hasHi
      | estIsNull (tSrc x) = SZero
      | tOp x == "=" && outOfRange (tSrc x) = SZero
      | any (\p -> boundsContradict (tOp p) (tSrc p) (tOp x) (tSrc x)) prior = SZero
      | otherwise =
          go (prior ++ [x]) rest (hasEq || tOp x == "=") (hasLo || tOp x `elem` [">", ">="]) (hasHi || tOp x `elem` ["<", "<="])
    outOfRange s = case literalValueOf s of
      Just v | isInteger t, isInteger (vType v), not (isNull v) -> let n = toInteger (intOf v) in n < intMin t || n > intMax t
      -- a non-integral decimal equals no key of an integer column
      Just v | isInteger t, not (isNull v), DDec (Decimal c sc) <- vDatum v -> sc > 0 && c `mod` (10 ^ sc) /= 0
      -- an f64 that no f32 holds exactly equals no key of an f32 column
      Just v | tKind t == KF32, tKind (vType v) == KF64, not (isNull v) ->
        let d = floatOf v in not (isNaN d) && (realToFrac (realToFrac d :: Float) :: Double) /= d
      _ -> False

foldEqPrefix :: Int -> Sel
foldEqPrefix 0 = SAll
foldEqPrefix n = foldl1 SAnd (replicate n (SFrac fracEquality))

orSels :: [Sel] -> Sel
orSels [] = SZero
orSels [x] = x
orSels xs = let (a, b) = splitAt (length xs `div` 2) xs in SOr (orSels a) (orSels b)

-- | An interval set's estimator disjuncts: an array contributes one equality per estimator element.
estimatorSpecs :: [Spec] -> [[Term]]
estimatorSpecs = concatMap expand
  where
    expand sp = case sp of
      Spec ts -> [ts]
      SpecArray arr ts -> case literalValueOf arr of
        Just v | isNull v -> []
        Just v -> [Term "=" (constExpr e) : ts | e <- arrElems (arrOf v)]
        Nothing -> replicate (fromIntegral defaultArrayElements) (Term "=" unknownPoint : ts)

isZeroSel :: Sel -> Bool
isZeroSel s = case s of
  SZero -> True
  _ -> False

-- | A tuple set's estimate (estimator.md §8.1): the member walk over estimated counts; zero for a
-- structurally empty consumed member; else the AND of the members' estimates, then, for a unique key
-- with every member consumed as a point, the OR of the K full-key equalities over it.
tupleSel :: [TMember] -> Int -> Bool -> Sel
tupleSel = tupleSelWith memberSelBase

-- | A consumed member's structural estimate (equality / interval set / range clip).
memberSelBase :: TMember -> Sel
memberSelBase tm = case tmSpecs tm of
  Just specs -> intervalSel (mType (tmMem tm)) specs (tmClip tm) False
  Nothing
    | tmPoint tm -> SFrac fracEquality
    | otherwise -> rangeTermsSel (mType (tmMem tm)) (tmClip tm)

tupleSelWith :: (TMember -> Sel) -> [TMember] -> Int -> Bool -> Sel
tupleSelWith memberSel tms memberCount unique = go (zip [0 :: Int ..] tms) 1 []
  where
    go [] prod acc = finish prod (reverse acc)
    go ((i, tm) : rest) prod acc
      | memberEmpty tm = SZero
      | i > 0 && count > 1 && prod * count > toInteger maxKeySetProbes = finish prod (reverse acc)
      | otherwise = go rest (prod * count) (tm : acc)
      where
        count = memberCount' tm
    finish prod consumed =
      let base = foldl1 SAnd (map memberSel consumed)
       in if unique && all tmPoint consumed && length consumed == memberCount
            then SAnd base (orSels (replicate (fromInteger prod) SUnique))
            else base
    ty = mType . tmMem
    memberCount' tm = case tmSpecs tm of
      Nothing -> 1
      Just specs -> toInteger (length [() | ts <- estimatorSpecs specs, not (isZeroSel (rangeTermsSel (ty tm) ts))])
    memberEmpty tm =
      let eqs = [tSrc x | x <- tmClip tm, tOp x == "="]
       in eqImpossible (tmMem tm) {mEqs = eqs}
            || (not (null (tmClip tm)) && isZeroSel (rangeTermsSel (ty tm) (tmClip tm)))
            || memberCount' tm == 0

intervalSel :: SqlType -> [Spec] -> [Term] -> Bool -> Sel
intervalSel t specs0 clip uniquePoints =
  let specs = estimatorSpecs specs0
      parts =
        [ if uniquePoints && not (null ts) && all ((== "=") . tOp) ts
            then (case rangeTermsSel t ts of SZero -> SZero; _ -> SUnique)
            else rangeTermsSel t ts
        | ts <- specs
        ]
      d = orSels parts
   in if null clip then d else SAnd d (rangeTermsSel t clip)

-- | A candidate's structural access selectivity (estimator.md §7, §8.1).
candidateSel :: Table -> [(Index, Maybe Expression)] -> Candidate -> Sel
candidateSel t ixPreds c = case cBound c of
  BFull -> SAll
  BPk eqs rng
    | any eqImpossible eqs -> SZero
    | length eqs == length (tblPrimaryKey t) && isNothing rng -> SUnique
    | otherwise -> prefixSel eqs rng
  BIndex ix eqs rng
    | any eqImpossible eqs -> SZero
    | ixUnique ix && length eqs == length (ixKeys ix) && isNothing rng -> SUnique
    | otherwise -> partialExtra ix (length eqs + maybe 0 (const 1) rng) (prefixSel eqs rng)
  BIndexScan ix -> partialExtra ix 0 SAll
  BPkSet m specs clip -> intervalSelS m specs clip True
  BIndexSet ix m specs clip -> partialExtra ix 1 (intervalSelS m specs clip (ixUnique ix && length (ixKeys ix) == 1))
  BPkTuple tms n _ -> tupleSelWith memberSelS tms n True
  BIndexTuple ix tms _ -> partialExtra ix (length tms) (tupleSelWith memberSelS tms (length (ixKeys ix)) (ixUnique ix))
  BGinMulti pairs -> orSels [SFrac fracMatching | _ <- pairs]
  BGin ix conj arms -> partialExtra ix 0 ((if conj then foldl1 SAnd else orSels) [SFrac fracMatching | _ <- arms])
  BGist ix comps -> partialExtra ix 0 (foldl1 SAnd [SFrac (if strat == GEqual then fracEquality else fracMatching) | (strat, _, _) <- comps])
  where
    stat m = mCol m >>= columnStat t
    -- each equality member refined by its column's facts, then the range member (statistics.md §6)
    eqSel m = fromMaybe (SFrac fracEquality) (case (stat m, mEqs m) of
      (Just cs, src : _) -> statBoundSourceSel cs "=" src
      _ -> Nothing)
    rangeSelS m = fromMaybe (rangeTermsSel (mType m) (mTerms m)) (stat m >>= \cs -> statBoundTermsSel cs [(tOp x, tSrc x) | x <- mTerms m])
    prefixSel eqs rng =
      let base = foldl SAnd SAll (map eqSel eqs)
          eqPart = if any (isJust . stat) eqs then base else foldEqPrefix (length eqs)
       in case rng of
            Nothing -> eqPart
            Just m -> SAnd eqPart (rangeSelS m)
    -- the interval set refined per disjunct and clip by the member's facts
    intervalSelS m specs clip uniquePoints = case stat m of
      Nothing -> intervalSel (mType m) specs clip uniquePoints
      Just cs ->
        let parts =
              [ case rangeTermsSel (mType m) ts of
                  SZero -> SZero
                  structural
                    | uniquePoints && not (null ts) && all ((== "=") . tOp) ts -> SUnique
                    | otherwise -> fromMaybe structural (statBoundTermsSel cs [(tOp x, tSrc x) | x <- ts])
              | ts <- estimatorSpecs specs
              ]
            d = orSels parts
         in if null clip then d else SAnd d (fromMaybe (rangeTermsSel (mType m) clip) (statBoundTermsSel cs [(tOp x, tSrc x) | x <- clip]))
    memberSelS tm = case stat (tmMem tm) of
      Nothing -> memberSelBase tm
      Just cs -> case tmSpecs tm of
        Just specs -> intervalSelS (tmMem tm) specs (tmClip tm) False
        Nothing
          | tmPoint tm -> fromMaybe (SFrac fracEquality) (case [x | x <- tmClip tm, tOp x == "="] of
              (x : _) -> statBoundSourceSel cs "=" (tSrc x)
              [] -> Nothing)
          | otherwise -> fromMaybe (rangeTermsSel (mType (tmMem tm)) (tmClip tm)) (statBoundTermsSel cs [(tOp x, tSrc x) | x <- tmClip tm])
    -- a partial index ANDs each predicate conjunct reading no constrained key column (§7)
    partialExtra ix constrained access = case (access, lookup (ixName ix) [(ixName i, p) | (i, p) <- ixPreds]) of
      (SZero, _) -> SZero
      (SUnique, _) -> SUnique
      (_, Just (Just p)) ->
        let readCols = [cOffset c + ikColumn k | k <- take constrained (ixKeys ix)]
         in foldl (\acc cj -> if any (`elem` readCols) (columnsOf cj) then acc else SAnd acc (predSel cj)) access (conjunctsOf p)
      _ -> access

columnsOf :: Expression -> [Int]
columnsOf e = case exNode e of
  NColumn i -> [i]
  NCompare _ x y -> columnsOf x ++ columnsOf y
  NAnd l r -> columnsOf l ++ columnsOf r
  NOr l r -> columnsOf l ++ columnsOf r
  NAdmitted _ os -> concatMap columnsOf os
  NCall _ os -> concatMap columnsOf os
  NIn _ cs -> concatMap columnsOf cs
  NChain cs -> concatMap columnsOf cs
  _ -> []

accessProvesEmpty :: Table -> [(Index, Maybe Expression)] -> [Candidate] -> Bool
accessProvesEmpty t ixPreds cs = any (\c -> case candidateSel t ixPreds c of SZero -> True; _ -> False) cs

indexTreeOf :: Table -> Name -> Maybe Tree
indexTreeOf t n = case [ixTree ix | ix <- tblIndexes t, ixName ix == n] of
  (x : _) -> Just x
  [] -> Nothing

usesIndexFetch :: AccessKind -> Bool
usesIndexFetch k = k `elem` [AkBtree, AkGist, AkGin, AkIndexSet]

-- | Per-candidate estimates over the complete WHERE (Go estimateScanCandidates): scan rows,
-- access pages (+ table point fetches), residual work per scan row, and optional row production.
estimateCandidates :: Table -> [(Index, Maybe Expression)] -> [Candidate] -> Maybe Expression -> Bool -> [(Candidate, Est)]
estimateCandidates t ixPreds cands wh produces =
  let n = fromIntegral (treeSize (tblRows t))
      sels = map (candidateSel t ixPreds) cands
      empty' = any (\s -> case s of SZero -> True; _ -> False) sels
      outSel = if empty' then SZero else maybe SAll predSel wh
      outRows = estSel outSel n
      tHeight = fromIntegral (treeHeight (tblRows t))
      filterNodes = maybe 0 opNodes wh
   in [ (c, Est (min outRows scanRows) n units)
      | (c, s) <- zip cands sels
      , let override = case cBound c of
              BGin ix conj arms -> ginOverride t ix conj arms
              BGinMulti pairs -> ginMultiOverride t pairs
              _ -> Nothing
            scanRows = maybe (estSel s n) (\(r, _, _) -> r) override
            accessName = case cBound c of
              BGin ix _ _ -> Just (ixName ix)
              _ -> candidateIndexName c
            (nodes, height) = case accessName of
              Just nm | Just tr <- indexTreeOf t nm -> (fromIntegral (scanPageCount tr), fromIntegral (treeHeight tr))
              _ -> (fromIntegral (scanPageCount (tblRows t)), tHeight)
            ginEntries = case override of
              Just (_, e, _) -> e
              Nothing -> if cKind c == AkGin then scanRows else if cKind c == AkGist then access else 0
            -- a multi-arm bound's structural pages: per distinct index, the selectivity over its
            -- node count clamped to [height, nodes], summed (gin.md §6.3)
            multiPages = case cBound c of
              BGinMulti pairs -> Just (foldl satAddE 0 [clampPages (estSel s (fromIntegral (scanPageCount (ixTree ix)))) (fromIntegral (scanPageCount (ixTree ix))) (fromIntegral (treeHeight (ixTree ix))) | ix <- distinctIx pairs])
              _ -> Nothing
            access = case override of
              Just (_, _, p) -> p
              Nothing | Just mp <- multiPages -> mp
              Nothing -> if cKind c == AkFull then nodes else clampPages (estSel s nodes) nodes height
            pages = if usesIndexFetch (cKind c) then satAddE access (satMulE scanRows tHeight) else access
            -- one index_fetch per table row a secondary-index candidate point-fetches (cost.md §3)
            fetches = if usesIndexFetch (cKind c) then scanRows else pkDescents t c s
            units = noUnits {uPage = pages, uRow = scanRows, uOps = satMulE scanRows filterNodes, uProduced = if produces then outRows else 0, uOther = ginEntries, uFetch = fetches}
      ]

distinctIx :: [(Index, GinArm)] -> [Index]
distinctIx = foldl (\acc (ix, _) -> if ixName ix `elem` map ixName acc then acc else acc ++ [ix]) []

-- | A multi-arm bound priced from term facts (gin.md §6.3): every arm's own column estimate; rows and
-- gin_entry summed (rows capped at the distinct arm columns' non-NULL rows, then the table's rows);
-- each index's pages scale its own arms' entries over its own total term occurrences.
ginMultiOverride :: Table -> [(Index, GinArm)] -> Maybe (Int64, Int64, Int64)
ginMultiOverride t pairs = do
  ests <- mapM armEst pairs
  let rows0 = foldl satAddE 0 [r | (_, _, (r, _)) <- ests]
      entries = foldl satAddE 0 [e | (_, _, (_, e)) <- ests]
      cols = foldl (\acc (_, col, _) -> if col `elem` acc then acc else acc ++ [col]) [] ests
      nonNull = foldl satAddE 0 [stNonNull cs | col <- cols, Just cs <- [columnStat t col]]
      rows = min (fromIntegral (treeSize (tblRows t))) (min nonNull rows0)
      pagesOf ix =
        let es = foldl satAddE 0 [e | (ix', _, (_, e)) <- ests, ixName ix' == ixName ix]
            keyCols = [ikColumn k | k <- ixKeys ix, ikColumn k >= 0]
            total = foldl satAddE 0 [tot | col <- keyCols, Just cs <- [columnStat t col], Just tot <- [ginTermTotal cs]]
            nodes = fromIntegral (scanPageCount (ixTree ix))
            height = fromIntegral (treeHeight (ixTree ix))
         in if es == 0 || nodes == 0 then 0 else max height (min nodes (Jed.Catalog.scaleCeil nodes es (max 1 total)))
  pure (rows, entries, foldl satAddE 0 (map pagesOf (distinctIx pairs)))
  where
    armEst (ix, a) = do
      let col = ikColumn (ixKeys ix !! gaPos a)
      cs <- columnStat t col
      v <- ginOperandValue (gaOperand a)
      est <- ginTermEstimate cs (ginQuery (gaOp a) (gaElem a) v)
      pure (ix, col, est)

-- | A provably empty candidate (estimator.md §9.1): its access predicate's structural selectivity is
-- zero, or it is a PK interval set whose plan-time readable sources build no interval. It wins an
-- exact cost tie.
provablyEmpty :: Table -> Candidate -> Bool
provablyEmpty t c = case cBound c of
  BPk eqs rng -> any eqImpossible eqs || maybe False rangeEmpty rng
  BIndex _ eqs rng -> any eqImpossible eqs || maybe False rangeEmpty rng
  BPkSet m specs clip -> structural m specs clip || exactEmpty (canonicalSet planMeter m specs clip) (specSources specs ++ map tSrc clip)
  BIndexSet _ m specs clip -> structural m specs clip
  BPkTuple tms n allFixed -> exactEmpty (pkTupleIntervals planMeter tms n allFixed) (concatMap tmSources tms)
  _ -> False
  where
    rangeEmpty m = isZeroSel (rangeTermsSel (mType m) (mTerms m))
    structural m specs clip =
      all (\ts -> isZeroSel (rangeTermsSel (mType m) (ts ++ clip))) (estimatorSpecs specs)
    exactEmpty act srcs
      | all readable srcs = planTime (fromIntegral . length <$> act) == Just 0
      | otherwise = False
    tmSources tm = maybe [] specSources (tmSpecs tm) ++ map tSrc (tmClip tm) ++ mEqs (tmMem tm) ++ map tSrc (mTerms (tmMem tm))
    specSources = concatMap (\sp -> case sp of Spec ts -> map tSrc ts; SpecArray a ts -> a : map tSrc ts)
    readable e = isJust (exFolded e) || case exNode e of NParam _ _ -> True; _ -> False

-- | The PK point descents a PK candidate estimates (estimator.md §8.1): one per whole-key point
-- interval, none into a one-leaf tree.
pkDescents :: Table -> Candidate -> Sel -> Int64
pkDescents t c s
  | treeHeight (tblRows t) < 2 = 0
  | isZeroSel s = 0
  | Just n <- exactDescents = n
  | otherwise = case cBound c of
      BPk eqs Nothing | length eqs == length (tblPrimaryKey t) -> 1
      BPkSet m specs _ ->
        fromIntegral (length [() | ts <- estimatorSpecs specs, not (null ts), all ((== "=") . tOp) ts, not (isZeroSel (rangeTermsSel (mType m) ts))])
      BPkTuple tms n _
        | length tms == n && all tmPoint' tms -> product [fromIntegral (memberPoints tm) | tm <- tms]
      _ -> 0
  where
    -- every source readable at plan time: the exact canonical set's whole-key points (§8.1)
    exactDescents = case cBound c of
      BPkSet m specs clip
        | length (tblPrimaryKey t) == 1, all readable (specSources specs ++ map tSrc clip) ->
            planTime (fromIntegral . pkPointFetches (tblRows t) <$> canonicalSet planMeter m specs clip)
      BPkTuple tms n allFixed
        | all readable (concatMap tmSources tms) ->
            planTime (fromIntegral . pkPointFetches (tblRows t) <$> pkTupleIntervals planMeter tms n allFixed)
      _ -> Nothing
    tmSources tm = maybe [] specSources (tmSpecs tm) ++ map tSrc (tmClip tm) ++ mEqs (tmMem tm) ++ map tSrc (mTerms (tmMem tm))
    specSources = concatMap (\sp -> case sp of Spec ts -> map tSrc ts; SpecArray a ts -> a : map tSrc ts)
    readable e = isJust (exFolded e) || case exNode e of NParam _ _ -> True; _ -> False
    tmPoint' tm = tmPoint tm || maybe False (all (\ts -> not (null ts) && all ((== "=") . tOp) ts) . estimatorSpecs) (tmSpecs tm)
    memberPoints tm = case tmSpecs tm of
      Just specs -> length (estimatorSpecs specs)
      Nothing -> 1 :: Int

-- | Runs a plan-time interval computation over readable sources; any error falls back (Nothing).
planTime :: IO Int64 -> Maybe Int64
planTime act = unsafePerformIO $ do
  r <- try act :: IO (Either SomeException Int64)
  pure (either (const Nothing) Just r)
{-# NOINLINE planTime #-}

planMeter :: Meter
planMeter = unsafePerformIO $ do
  sc <- newSessionCost
  newMeter sc maxBound 0 0 utcZone emptyEnvironment mempty
{-# NOINLINE planMeter #-}

-- | The selected scan's own node estimate: access work and row reads only; rows are scan rows,
-- logical rows the table's row count (Go estimateSelectedScan).
scanEstimate :: Table -> [(Index, Maybe Expression)] -> Candidate -> Est
scanEstimate t ixPreds c =
  case estimateCandidates t ixPreds [c] Nothing False of
    [(_, Est _ n u)] -> Est (uRow u) n u {uOps = 0, uProduced = 0}
    _ -> emptyEst

-- Execution -------------------------------------------------------------------------------------

-- | A lower bound is inclusive; an upper bound carries its inclusivity.
type Interval = (Maybe B.ByteString, Maybe (B.ByteString, Bool))

successor :: B.ByteString -> Maybe B.ByteString
successor p = case B.findIndexEnd (/= 255) p of
  Nothing -> Nothing
  Just i -> Just (B.snoc (B.take i p) (B.index p i + 1))

-- | A probe in a member's key space. KMoved is a value of another bytes(n) width (host-types.md §8):
-- the key just above it (False: the value sorts just below the key) or just below it (True).
data KeyVal = KNull | KOut Ordering | KNoMatch | KBytes B.ByteString | KMoved Bool B.ByteString

-- | Encode a source value in the member's key space.
keyOf :: Member -> Value -> IO (Maybe KeyVal)
keyOf m v
  | isNull v = pure (Just KNull)
  | isInteger (mType m) && isInteger (vType v) =
      let n = toInteger (intOf v)
       in if n < intMin (mType m)
            then pure (Just (KOut LT))
            else if n > intMax (mType m) then pure (Just (KOut GT)) else enc (vInt (mType m) (fromInteger n))
  | tKind (mType m) == KDecimal && isInteger (vType v) = enc (vDec (decFromInteger (toInteger (intOf v))))
  | isInteger (mType m) && tKind (vType v) == KDecimal = case decToIntegerExact (decOf v) of
      Right n
        | n < intMin (mType m) -> pure (Just (KOut LT))
        | n > intMax (mType m) -> pure (Just (KOut GT))
        | otherwise -> enc (vInt (mType m) (fromInteger n))
      Left _ -> pure (Just KNoMatch)
  -- the float pair (cost.md §3): an f32 element widens exactly; an f64 element is an f32 key point
  -- only when it holds exactly (a NaN is the NaN)
  | tKind (mType m) == KF64 && tKind (vType v) == KF32 = enc (vFloat (mType m) (floatOf v))
  | tKind (mType m) == KF32 && tKind (vType v) == KF64 =
      let d = floatOf v
          f = realToFrac d :: Float
       in if isNaN d || realToFrac f == d then enc (vFloat (mType m) (if isNaN d then d else realToFrac f)) else pure (Just KNoMatch)
  -- a class-rule use holds fewer values than its type (host-types.md §8, layout-classes.md §13.7
  -- 7i item 6): an integer beyond the use's class is out of range, a body of another width moves
  | Just c <- hostUseClass (mType m), c `elem` [HcInt16, HcInt32, HcInt64], DInt n <- vDatum v =
      let (lo, hi) = classRange c
       in if toInteger n < lo then pure (Just (KOut LT)) else if toInteger n > hi then pure (Just (KOut GT)) else enc v {vType = mType m}
  | Just (HcBytes w) <- hostUseClass (mType m), DBytes b <- vDatum v, B.length b /= w = do
      let above = B.length b > w
          body = if above then B.take w b else b <> B.replicate (w - B.length b) 0
      k <- enc (Value (mType m) (DBytes body))
      pure $ case k of
        Just (KBytes bs) -> Just (KMoved above bs)
        other -> other
  | tKind (mType m) == tKind (vType v) = enc v {vType = mType m}
  | otherwise = pure Nothing
  where
    classRange c = case c of
      HcInt16 -> (-32768, 32767)
      HcInt32 -> (-2147483648, 2147483647)
      _ -> (-9223372036854775808, 9223372036854775807)
    enc x0 = do
      x <- throwR (collateKey (mColl m) x0)
      bytes <- throwR (if mSlot m then encodeOrderedSlot x (mDesc m) (mNullsFirst m) else encodeKey x)
      pure (Just (KBytes bytes))

sourceValue :: Meter -> Expression -> IO Value
sourceValue m e = case (exFolded e, exNode e) of
  (Just v, _) -> pure v
  (_, NParam _ v) -> pure v
  _ -> unmetered m (exRun e m)

presentTag :: Member -> B.ByteString
presentTag m = B.singleton $ case (mDesc m, mNullsFirst m) of
  (False, False) -> 0
  (False, True) -> 1
  (True, True) -> 0xFF
  (True, False) -> 0xFE

-- | The base interval of a member under prefix p (absent bounds).
baseInterval :: Member -> B.ByteString -> Interval
baseInterval m p
  | mSlot m = let q = p <> presentTag m in (Just q, fmap (\s -> (s, False)) (successor q))
  | B.null p = (Nothing, Nothing)
  | otherwise = (Just p, fmap (\s -> (s, False)) (successor p))

raiseLo :: Interval -> B.ByteString -> Interval
raiseLo (lo, hi) k = (Just (maybe k (max k) lo), hi)

lowerHi :: Interval -> (B.ByteString, Bool) -> Interval
lowerHi (lo, hi) h = (lo, Just (maybe h (minHi h) hi))
  where
    minHi a@(x, ix) b@(y, iy) = case compare x y of
      LT -> a
      GT -> b
      EQ -> (x, ix && iy)

intervalEmpty :: Interval -> Bool
intervalEmpty (Just l, Just (h, inc)) = l > h || (l == h && not inc)
intervalEmpty _ = False

-- | Apply one term (with key bytes k already prefixed) to an interval; Nothing = empty.
applyTerm :: Member -> String -> B.ByteString -> Interval -> Maybe Interval
applyTerm m op0 k iv =
  let op = if mDesc m then flipOp op0 else op0
   in case op of
        "=" ->
          if mSlot m
            then Just (lowerHi (raiseLo iv k) (maybe (k, True) (\s -> (s, False)) (successor k)))
            else Just (lowerHi (raiseLo iv k) (k, True))
        ">=" -> Just (raiseLo iv k)
        ">" -> fmap (raiseLo iv) (successor k)
        "<=" -> Just (maybe iv (\s -> lowerHi iv (s, False)) (successor k))
        "<" -> Just (lowerHi iv (k, False))
        _ -> Just iv

-- | Apply terms whose sources are evaluated now; an out-of-range integer either drops its term or
-- empties the interval.
applyTerms :: Meter -> Member -> B.ByteString -> [Term] -> Interval -> IO (Maybe Interval)
applyTerms m mem p ts iv0 = foldM step (Just iv0) ts
  where
    step Nothing _ = pure Nothing
    step (Just iv) (Term op src) = do
      v <- sourceValue m src
      kv <- keyOf mem v
      pure $ case kv of
        Nothing -> Just iv
        Just KNull -> Nothing
        Just KNoMatch -> if op == "=" then Nothing else Just iv
        Just (KOut LT) -> if op `elem` ["=", "<", "<="] then Nothing else Just iv
        Just (KOut _) -> if op `elem` ["=", ">", ">="] then Nothing else Just iv
        Just (KBytes k) -> applyTerm mem op (p <> k) iv
        Just (KMoved above k)
          | op `elem` [">", ">="] -> applyTerm mem (if above then ">" else ">=") (p <> k) iv
          | op `elem` ["<", "<="] -> applyTerm mem (if above then "<=" else "<") (p <> k) iv
          | otherwise -> Nothing

-- | The equality prefix bytes, or Nothing when provably empty.
eqPrefix :: Meter -> [Member] -> IO (Maybe B.ByteString)
eqPrefix m = foldM step (Just B.empty)
  where
    step Nothing _ = pure Nothing
    step (Just p) mem = do
      keys <- forM (mEqs mem) $ \s -> sourceValue m s >>= keyOf mem
      case keys of
        (Just (KBytes k) : rest)
          | all (sameAs k) rest -> do
              -- the member's own ranges must admit the point
              ok <- applyTerms m mem B.empty (mTerms mem) (Just k, Just (k, True))
              pure (if maybe True intervalEmpty ok then Nothing else Just (p <> k))
        _ -> pure Nothing
    sameAs k (Just (KBytes k')) = k == k'
    sameAs _ _ = False

-- | Canonical disjoint intervals of a set: clip each disjunct, drop empties, sort, merge.
canonicalSet :: Meter -> Member -> [Spec] -> [Term] -> IO [Interval]
canonicalSet m mem specs clip = do
  let one ts = do
        a <- applyTerms m mem B.empty ts (baseInterval mem B.empty)
        case a of
          Nothing -> pure Nothing
          Just iv -> applyTerms m mem B.empty clip iv
  ivss <- forM specs $ \sp -> case sp of
    Spec ts -> (: []) <$> one ts
    SpecArray arr ts | NCall "$unfolded" [] <- exNode arr -> (: []) <$> one ts
    SpecArray arr ts -> do
      av <- sourceValue m arr
      if isNull av
        then pure []
        else forM (arrElems (arrOf av)) $ \e -> one (Term "=" (constExpr e) : ts)
  let ivs = concat ivss
  let live = [iv | Just iv <- ivs, not (intervalEmpty iv)]
      sorted = sortBy (comparing fst) live
      fixed = not (mSlot mem) && fixedWidthType (mType mem)
  pure (mergeIntervals fixed sorted)

-- | Merge sorted intervals that overlap or touch (or, over fixed-width keys, are closed and
-- byte-adjacent).
mergeIntervals :: Bool -> [Interval] -> [Interval]
mergeIntervals fixed0 = merge fixed0
  where
    merge _ [] = []
    merge fixed (x : xs) = go x xs
      where
        go cur [] = [cur]
        go cur@(clo, chi) (n@(nlo, nhi) : rest)
          | touches chi nlo = go (clo, maxHi chi nhi) rest
          | otherwise = cur : go n rest
        touches Nothing _ = True
        touches _ Nothing = True
        touches (Just (h, inc)) (Just l) = l <= h || (fixed && inc && successor h == Just l)
        maxHi Nothing _ = Nothing
        maxHi _ Nothing = Nothing
        maxHi a@(Just (x', ix)) b@(Just (y, iy)) = case compare x' y of
          GT -> a
          LT -> b
          EQ -> Just (x', ix || iy)

-- | A point member's sorted, de-duplicated keys (never merged), each inside the member's clip; with
-- no set, the single point its equalities agree on.
memberPoints :: Meter -> TMember -> IO [B.ByteString]
memberPoints m tm = do
  let mem = tmMem tm
      base = baseInterval mem B.empty
  clipIv <- applyTerms m mem B.empty (tmClip tm) base
  case clipIv of
    Just civ | not (intervalEmpty civ) -> case tmSpecs tm of
      Nothing -> pure (maybe [] pure (fst civ))
      Just specs -> do
        ks <- forM specs $ \sp -> case sp of
          SpecArray arr ts -> do
            w <- if null ts then pure (Just civ) else applyTerms m mem B.empty ts civ
            case w of
              Just within | not (intervalEmpty within) -> do
                av <- sourceValue m arr
                if isNull av
                  then pure []
                  else do
                    keys <- forM (arrElems (arrOf av)) (keyOf mem)
                    pure [k | Just (KBytes k) <- keys, inside k within]
              _ -> pure []
          Spec ts -> do
            iv <- applyTerms m mem B.empty ts base
            pure $ case iv of
              Just i | not (intervalEmpty i), Just lo <- fst i, inside lo civ -> [lo]
              _ -> []
        pure (dedupe (sortBy compare (concat ks)))
    _ -> pure []
  where
    inside k (lo, hi) = maybe True (<= k) lo && maybe True (\(h, inc) -> k < h || (inc && k == h)) hi
    dedupe xs = case xs of
      (a : b : rest) | a == b -> dedupe (b : rest)
      (a : rest) -> a : dedupe rest
      [] -> []

-- | The final member's canonical intervals: its set clipped by its clip, or its clip's interval.
finalIntervals :: Meter -> TMember -> IO [Interval]
finalIntervals m tm = case tmSpecs tm of
  Just specs -> canonicalSet m (tmMem tm) specs (tmClip tm)
  Nothing -> do
    iv <- applyTerms m (tmMem tm) B.empty (tmClip tm) (baseInterval (tmMem tm) B.empty)
    pure [i | Just i <- [iv], not (intervalEmpty i)]

-- | Evaluate a tuple set's members in key order (cost.md §3): the point members' cartesian product
-- as prefixes, and the final member's intervals when consumed; a later member with more than one
-- point that would take the product over the probe cap ends the walk unconsumed. An empty member
-- empties the set. Returns (prefixes, final intervals, members consumed, whether the final one was).
expandTuple :: Meter -> [TMember] -> IO ([B.ByteString], [Interval], Int, Bool)
expandTuple m = go [B.empty] 0
  where
    go ps consumed [] = pure (ps, [], consumed, False)
    go ps consumed (tm : rest)
      | tmPoint tm = do
          pts <- memberPoints m tm
          step (length pts) $ go [p <> k | p <- ps, k <- pts] (consumed + 1) rest
      | otherwise = do
          fin <- finalIntervals m tm
          step (length fin) $ pure (ps, fin, consumed + 1, True)
      where
        step count next
          | count == 0 = pure ([], [], 0, False)
          | consumed > 0 && count > 1 && count > maxKeySetProbes `div` length ps = pure (ps, [], consumed, False)
          | otherwise = next

-- | A composite-PK tuple set's canonical storage-key intervals.
pkTupleIntervals :: Meter -> [TMember] -> Int -> Bool -> IO [Interval]
pkTupleIntervals m tms memberCount allFixed = do
  (ps, fin, consumed, hasFinal) <- expandTuple m tms
  let complete = consumed == memberCount && not hasFinal
      succEx x = fmap (\s -> (s, False)) (successor x)
      one p
        | complete = [(Just p, Just (p, True))]
        | not hasFinal = [(if B.null p then Nothing else Just p, succEx p)]
        | otherwise =
            [ iv
            | (lo, hi) <- fin
            , let lo' = case lo of
                    Nothing -> if B.null p then Nothing else Just p
                    Just l -> Just (p <> l)
                  hi' = case hi of
                    Nothing -> if B.null p then Nothing else succEx p
                    Just (h, True) -> succEx (p <> h)
                    Just (h, False) -> Just (p <> h, False)
                  iv = (lo', hi')
            , not (intervalEmpty iv)
            ]
  pure (mergeIntervals allFixed (sortBy (comparing fst) (concatMap one ps)))

-- | A multi-column index tuple set's probes in index-key order: each prefix a proper-prefix range
-- (an entry's key continues with the storage key) or the final member's slot intervals under it.
indexTupleIntervals :: Meter -> [TMember] -> Bool -> IO [Interval]
indexTupleIntervals m tms allFixed = do
  (ps, fin, _, hasFinal) <- expandTuple m tms
  let succEx x = fmap (\s -> (s, False)) (successor x)
      one p
        | not hasFinal = [(Just p, succEx p)]
        | otherwise =
            [ iv
            | (lo, hi) <- fin
            , let iv = (Just (maybe p (p <>) lo), maybe (succEx p) (\(h, inc) -> Just (p <> h, inc)) hi)
            , not (intervalEmpty iv)
            ]
      out = sortBy (comparing fst) (concatMap one ps)
  pure (if allFixed && length out > 1 then mergeIntervals True out else out)

fixedWidthType :: SqlType -> Bool
fixedWidthType t = (tKind t `elem` [KI16, KI32, KI64, KF32, KF64, KBool, KDate, KTimestamp, KTimestamptz, KTime, KUuid, KInterval] && fixedWidth t >= 0) || (tKind t == KHost && fixedWidth t > 0)

boundOf :: Interval -> (Bound', Bound')
boundOf (lo, hi) = (fmap (\l -> (l, True)) lo, hi)

type Bound' = Maybe (B.ByteString, Bool)

-- | Strip an index entry's key slots to recover the row's storage key.
storageKeyOf :: Index -> B.ByteString -> B.ByteString
storageKeyOf ix key = go (ixKeys ix) key
  where
    go [] rest = rest
    go (k : ks) bs = go ks (B.drop (slotLength k bs) bs)

slotLength :: IndexKey -> B.ByteString -> Int
slotLength k bs
  | B.null bs = 0
  | tag == nullTag = 1
  | otherwise = 1 + bodyLength (ikType k) (if ikDesc k then B.map (255 -) (B.drop 1 bs) else B.drop 1 bs)
  where
    tag = B.head bs
    nullTag = case (ikDesc k, ikNullsFirst k) of
      (False, False) -> 1
      (False, True) -> 0
      (True, True) -> 0xFE
      (True, False) -> 0xFF

bodyLength :: SqlType -> B.ByteString -> Int
bodyLength t bs = case tKind t of
  KText -> term 0
  KBytea -> term 0
  -- a fixed-width host class keys as its built-in twin (its width); a varbytes body as bytea (host-types.md §4)
  KHost | fixedWidth t > 0 -> fixedWidth t
  KHost -> term 0
  KDecimal -> case B.uncons bs of
    Just (4, _) -> 1
    Just (5, rest) -> 1 + 4 + decTerm 0 (B.drop 4 rest) 0
    Just (3, rest) -> 1 + 4 + decTerm 0 (B.drop 4 rest) 255
    _ -> 1
  KInterval -> 16
  KBpchar -> term 0
  -- the self-delimiting container and enum bodies (encoding.md §2.11/§2.14/§2.15/§2.17)
  KEnum -> maybe (B.length bs) (+ 1) (B.elemIndex 0 bs)
  KRange -> case B.uncons bs of
    Just (1, _) ->
      let et = fromMaybe tUnknown (tElement t)
          side i unb = case byteAt i of
            Just b | b == unb -> i + 1
            Just 1 -> let j = i + 1 in j + bodyLength et (B.drop j bs) + 1
            _ -> B.length bs
       in side (side 1 0) 2
    _ -> 1
  KArray ->
    let et = fromMaybe tUnknown (tElement t)
        elems i = case byteAt i of
          Just 0 -> let n = maybe 0 fromIntegral (byteAt (i + 1)) in i + 2 + 8 * n
          Just 2 -> elems (i + 1)
          Just 1 -> elems (i + 1 + bodyLength et (B.drop (i + 1) bs))
          _ -> B.length bs
     in elems 0
  k | k == KComposite || k == KRecord ->
    let field i ft = case byteAt i of
          Just 0 -> i + 1 + bodyLength ft (B.drop (i + 1) bs)
          _ -> i + 1
     in foldl field 0 (map fieldType (tFields t))
  _ -> max 0 (fixedWidth t)
  where
    byteAt i = if i < B.length bs then Just (B.index bs i) else Nothing
    term i
      | i + 1 >= B.length bs = B.length bs
      | B.index bs i == 0 && B.index bs (i + 1) == 1 = i + 2
      | B.index bs i == 0 = term (i + 2)
      | otherwise = term (i + 1)
    decTerm i rest terminator
      | i >= B.length rest = i
      | B.index rest i == terminator = i + 1
      | otherwise = decTerm (i + 1) rest terminator

-- | The PK point descents among a table bound's intervals (cost.md §3 "index_fetch"): each whole-key
-- point interval is one descent, charged one index_fetch, except into a one-leaf tree.
pkPointFetches :: Tree -> [Interval] -> Int
pkPointFetches tree ivs
  | treeHeight tree <= 1 = 0
  | otherwise = length [() | (Just l, Just (h, True)) <- ivs, l == h]

-- | Run an access path: charge its page block, then return the admitted table entries in the
-- path's emission order (storage order, or the named index's order).
runAccess :: Meter -> Table -> Candidate -> IO [Entry]
runAccess m t c = case cBound c of
  BFull -> do
    block (scanPageCount tree)
    pure (treeEntries tree)
  BPk eqs rng -> do
    pre <- eqPrefix m eqs
    case pre of
      Nothing -> pure []
      Just p -> do
        iv <-
          if length eqs == length (tblPrimaryKey t) && isNothing rng
            then pure (Just (Just p, Just (p, True)))
            else case rng of
              Nothing -> pure (Just (baseInterval (head eqs) {mSlot = False} p))
              Just mem -> applyTerms m mem p (mTerms mem) (baseInterval mem p)
        tableInterval iv
  BPkSet mem specs clip -> do
    ivs <- canonicalSet m mem specs clip
    let parts = [(rangePageCount tree lo hi, treeRange tree lo hi) | iv <- ivs, let (lo, hi) = boundOf iv]
    blockFetch (sum (map fst parts)) (pkPointFetches tree ivs)
    pure (concatMap snd parts)
  BIndex ix eqs rng -> do
    pre <- eqPrefix m eqs
    case pre of
      Nothing -> pure []
      Just p -> do
        iv <- case rng of
          Nothing -> pure (Just (Just p, fmap (\s -> (s, False)) (successor p)))
          Just mem -> applyTerms m mem p (mTerms mem) (baseInterval mem p)
        case iv of
          Just i | not (intervalEmpty i) -> indexIntervals ix [i]
          _ -> pure []
  BIndexScan ix -> indexIntervals ix [(Nothing, Nothing)]
  BIndexSet ix mem specs clip -> do
    ivs <- canonicalSet m mem specs clip
    indexIntervals ix ivs
  BPkTuple tms n fixed -> do
    ivs <- pkTupleIntervals m tms n fixed
    let parts = [(rangePageCount tree lo hi, treeRange tree lo hi) | iv <- ivs, let (lo, hi) = boundOf iv]
    blockFetch (sum (map fst parts)) (pkPointFetches tree ivs)
    pure (concatMap snd parts)
  BIndexTuple ix tms fixed -> indexTupleIntervals m tms fixed >>= indexIntervals ix
  BGinMulti pairs -> ginGatherMulti m pairs >>= gathered
  BGin ix conj arms -> ginGather m ix conj arms >>= gathered
  BGist ix comps -> gistGather m t ix comps >>= gathered
  where
    gathered g = case g of
      Nothing -> do
        block (scanPageCount tree)
        pure (treeEntries tree)
      Just keys -> do
        let fetches = [(pointPageCount tree k, treeGet tree k) | k <- keys]
        blockFetch (sum (map fst fetches)) (length fetches)
        pure (catMaybes (map snd fetches))
    tree = tblRows t
    block n = blockFetch n 0
    -- the up-front block: page reads plus one index_fetch per table row a secondary-index hit
    -- point-fetches (cost.md §3 "index_fetch"), charged together
    blockFetch n f = do
      chargeN m (fromIntegral n * costPageRead + fromIntegral f * costIndexFetch)
      guard m
    tableInterval iv = case iv of
      Just i | not (intervalEmpty i) -> do
        let (lo, hi) = boundOf i
        blockFetch (rangePageCount tree lo hi) (pkPointFetches tree [i])
        pure (treeRange tree lo hi)
      _ -> pure []
    indexIntervals ix ivs = do
      let itree = ixTree ix
          parts = [(rangePageCount itree lo hi, treeRange itree lo hi) | iv <- ivs, let (lo, hi) = boundOf iv]
          keys = [storageKeyOf ix (eKey e) | e <- concatMap snd parts]
          fetches = [(pointPageCount tree k, treeGet tree k) | k <- keys]
      blockFetch (sum (map fst parts) + sum (map fst fetches)) (length fetches)
      pure (catMaybes (map snd fetches))

-- | The streaming (LIMIT short-circuit) form: a contiguous bound charges its page block up front;
-- an ordered-index bound charges its index block up front and each row's point fetch on pull; an
-- interval set charges each interval's block on its first pull (cost.md §3 "LIMIT short-circuit").
-- The sink returns False to stop. A storage-order path may be walked in reverse.
streamAccess :: Meter -> Table -> Candidate -> Bool -> (Entry -> IO Bool) -> IO ()
streamAccess m t c rev sink = case cBound c of
  BIndex ix eqs rng -> do
    pre <- eqPrefix m eqs
    case pre of
      Nothing -> pure ()
      Just p -> do
        iv <- case rng of
          Nothing -> pure (Just (Just p, fmap (\s -> (s, False)) (successor p)))
          Just mem -> applyTerms m mem p (mTerms mem) (baseInterval mem p)
        case iv of
          Just i | not (intervalEmpty i) -> do
            let (lo, hi) = boundOf i
            block (rangePageCount (ixTree ix) lo hi)
            _ <- fetchEach ix (ixOrient ix (treeRange (ixTree ix) lo hi))
            pure ()
          _ -> pure ()
  BIndexScan ix -> walkIndex m t ix rev sink
  BGist ix comps -> gistGather m t ix comps >>= streamGathered
  BGinMulti pairs -> ginGatherMulti m pairs >>= streamGathered
  BGin ix conj arms -> ginGather m ix conj arms >>= streamGathered
  BIndexSet ix mem specs clip -> do
    ivs <- canonicalSet m mem specs clip
    let go [] = pure ()
        go (iv : rest) = do
          let (lo, hi) = boundOf iv
          block (rangePageCount (ixTree ix) lo hi)
          more <- fetchEach ix (ixOrient ix (treeRange (ixTree ix) lo hi))
          if more then go rest else pure ()
    go (orient ivs) >> pure ()
  BIndexTuple ix tms fixed -> do
    ivs <- indexTupleIntervals m tms fixed
    let go [] = pure ()
        go (iv : rest) = do
          let (lo, hi) = boundOf iv
          block (rangePageCount (ixTree ix) lo hi)
          more <- fetchEach ix (ixOrient ix (treeRange (ixTree ix) lo hi))
          if more then go rest else pure ()
    go (orient ivs) >> pure ()
  BPkTuple tms n fixed -> pkTupleIntervals m tms n fixed >>= streamPk
  BPkSet mem specs clip -> canonicalSet m mem specs clip >>= streamPk
  _ -> do
    es <- runAccess m t c
    _ <- each (orient es)
    pure ()
  where
    streamPk ivs = do
      let tree = tblRows t
          go [] = pure ()
          go (iv : rest) = do
            let (lo, hi) = boundOf iv
            chargeN m (fromIntegral (rangePageCount tree lo hi) * costPageRead + fromIntegral (pkPointFetches tree [iv]) * costIndexFetch)
            guard m
            more <- each (orient (treeRange tree lo hi))
            if more then go rest else pure ()
      go (orient ivs)
    streamGathered g = case g of
      Nothing -> do
        block (scanPageCount (tblRows t))
        _ <- each (orient (treeEntries (tblRows t)))
        pure ()
      Just keys -> do
        let go [] = pure ()
            go (k : ks) = do
              fetchBlock (pointPageCount (tblRows t) k)
              case treeGet (tblRows t) k of
                Nothing -> go ks
                Just row -> do
                  continue <- sink row
                  if continue then go ks else pure ()
        go keys
    orient xs = if rev then reverse xs else xs
    ixOrient ix es = if rev then backwardGroups ix es else es
    block n = do
      chargeN m (fromIntegral n * costPageRead)
      guard m
    -- a streamed row's point-lookup block: its page reads and its index_fetch (cost.md §3)
    fetchBlock n = do
      chargeN m (fromIntegral n * costPageRead + costIndexFetch)
      guard m
    each [] = pure True
    each (e : es) = do
      continue <- sink e
      if continue then each es else pure False
    fetchEach ix entries = go entries
      where
        go [] = pure True
        go (e : es) = do
          let k = storageKeyOf ix (eKey e)
          fetchBlock (pointPageCount (tblRows t) k)
          case treeGet (tblRows t) k of
            Nothing -> go es
            Just row -> do
              continue <- sink row
              if continue then go es else pure False

-- | The up-front block a streaming scan charges before its first pull (LIMIT 0 reads no row).
accessBlockOnly :: Meter -> Table -> Candidate -> IO ()
accessBlockOnly m t c = case cBound c of
  BIndex {} -> indexBlock
  BIndexScan ix -> charge' (scanPageCount (ixTree ix))
  BGinMulti pairs -> () <$ ginGatherMulti m pairs
  BGin ix conj arms -> () <$ ginGather m ix conj arms
  BGist ix comps -> () <$ gistGather m t ix comps
  BPkSet {} -> pure ()
  BIndexSet {} -> pure ()
  BPkTuple {} -> pure ()
  BIndexTuple {} -> pure ()
  _ -> () <$ runAccess m t c
  where
    charge' n = chargeN m (fromIntegral n * costPageRead) >> guard m
    indexBlock = case cBound c of
      BIndex ix eqs rng -> do
        pre <- eqPrefix m eqs
        case pre of
          Nothing -> pure ()
          Just p -> do
            iv <- case rng of
              Nothing -> pure (Just (Just p, fmap (\s -> (s, False)) (successor p)))
              Just mem -> applyTerms m mem p (mTerms mem) (baseInterval mem p)
            case iv of
              Just i | not (intervalEmpty i) -> let (lo, hi) = boundOf i in charge' (rangePageCount (ixTree ix) lo hi)
              _ -> pure ()
      _ -> pure ()

-- | A whole-index walk in key order with lazy point fetches (the order-only top-N walk).
walkIndex :: Meter -> Table -> Index -> Bool -> (Entry -> IO Bool) -> IO ()
walkIndex m t ix backward sink = do
  chargeN m (fromIntegral (scanPageCount (ixTree ix)) * costPageRead)
  guard m
  let go [] = pure ()
      go (e : es) = do
        let k = storageKeyOf ix (eKey e)
        chargeN m (fromIntegral (pointPageCount (tblRows t) k) * costPageRead + costIndexFetch)
        guard m
        case treeGet (tblRows t) k of
          Nothing -> go es
          Just row -> do
            continue <- sink row
            if continue then go es else pure ()
  go ((if backward then backwardGroups ix else id) (treeEntries (ixTree ix)))

-- | Index entries walked backward over tie groups and forward within each (indexes.md §11.1): a
-- group is a run of entries whose key bytes before the storage-key suffix are equal.
backwardGroups :: Index -> [Entry] -> [Entry]
backwardGroups ix es = concat (reverse (groupBy sameGroup es))
  where
    prefix e = let k = eKey e in B.take (B.length k - B.length (storageKeyOf ix k)) k
    sameGroup a b = prefix a == prefix b

indexEntryStorageKey :: Index -> B.ByteString -> B.ByteString
indexEntryStorageKey = storageKeyOf

-- Rendering -------------------------------------------------------------------------------------

renderSource :: Expression -> String
renderSource e = case (exFolded e, exNode e) of
  (_, NParam i _) -> "$" ++ show i
  (_, NOuter _) -> "outer"
  -- a bound literal is a single-line token: integers, booleans, decimals, quoted text, and floats
  -- (PostgreSQL float8out) spell; any other value (NULL included) is `<value>` (explain.md §5)
  (Just v, _)
    | isNull v -> "<value>"
    | otherwise -> case vDatum v of
        DText s -> quoteExplain s
        _ | tKind (vType v) `elem` [KI16, KI32, KI64, KBool, KDecimal, KF32, KF64] -> renderValue utcZone v
        _ -> "<value>"
  (_, NColumn _) -> "join"
  _ -> "<value>"

arraysNote :: [Spec] -> String
arraysNote specs = let k = length [() | SpecArray _ _ <- specs] in if k > 0 then "; arrays=" ++ show k else ""

memberText :: Member -> [String]
memberText mem = [mName mem ++ " = " ++ renderSource s | s <- mEqs mem]

candidateDetail :: Candidate -> String
candidateDetail c = prefix ++ case cBound c of
  BFull -> "Full scan"
  BPk eqs rng -> "PK bound: " ++ joinAnd (concatMap memberText eqs ++ maybe [] (\mem -> [mName mem ++ " " ++ tOp x ++ " " ++ renderSource (tSrc x) | x <- mTerms mem]) rng)
  BIndex ix _ _ -> "Index bound: using " ++ ixName ix
  BIndexScan ix -> "Index scan: using " ++ ixName ix
  BPkSet mem specs _ -> "PK interval set: " ++ mName mem ++ "; intervals=" ++ show (length specs) ++ arraysNote specs
  BIndexSet ix _ specs _ -> "Index interval set: using " ++ ixName ix ++ "; intervals=" ++ show (length specs) ++ arraysNote specs
  BPkTuple tms _ _ -> let specs = concatMap (fromMaybe [] . tmSpecs) tms in "PK interval set: " ++ commaJoin (map (mName . tmMem) tms) ++ "; intervals=" ++ show (length specs) ++ arraysNote specs
  BIndexTuple ix tms _ -> let specs = concatMap (fromMaybe [] . tmSpecs) tms in "Index interval set: using " ++ ixName ix ++ " (" ++ commaJoin (map (mName . tmMem) tms) ++ "); intervals=" ++ show (length specs) ++ arraysNote specs
  BGin ix _ _ -> "GIN bound: using " ++ ixName ix
  BGinMulti pairs -> "GIN bound: using " ++ intercalate ", " (map ixName (distinctIx pairs))
  BGist ix _ -> "GiST bound: using " ++ ixName ix
  where
    prefix = if cSibling c then "Index-nested-loop " else ""
    commaJoin xs = case xs of
      [] -> ""
      _ -> foldr1 (\a b -> a ++ ", " ++ b) xs
    joinAnd [] = ""
    joinAnd xs = foldr1 (\a b -> a ++ " and " ++ b) xs

_unusedA :: (Maybe Int -> Int, [Maybe Int] -> [Int])
_unusedA = (fromMaybe 0, mapMaybe id)

-- GIN execution (gin.md §6) -------------------------------------------------------------------------

-- | Evaluate every arm's operand and extract its terms (unmetered), then gather: Nothing is the
-- full-scan fallback; otherwise the candidate storage keys, ascending.
-- | A GiST-bounded scan's candidate storage keys (gist.md §5/§6), sorted; Nothing for the full-scan
-- fallback (`col @> 'empty'`). Charges page_read per resident-tree node visited and gist_descent
-- per interior node. A NULL (or empty-&&) query matches nothing.
gistGather :: Meter -> Table -> Index -> [(GStrategy, SqlType, Expression)] -> IO (Maybe [B.ByteString])
gistGather m _ ix comps = do
  -- every component's operand first, in key order (gist.md §5.2)
  vs <- mapM (\(_, _, q) -> unmetered m (exRun q m)) comps
  let query (strat, ct, _) v = case (strat, vDatum v) of
        (_, DNull) -> Left True
        (GEqual, _) -> case elementEqual v ct >>= either (const Nothing) Just . encodeKey of
          Just k -> Right (QScalar k)
          Nothing -> Left True
        -- an empty @> query leaves its column unconstrained
        (GContains, DRange r) | rgEmpty r -> Left False
        (_, DRange r) | rgEmpty r -> Left True
        (_, DRange r) -> Right (QRange r)
        (GHostOp sym, DBytes qb) | Just g <- hostInfo ct >>= hiGist -> Right (QHost (\bd -> grConsistent g bd sym qb))
        _ -> Left True
      qs = zipWith query comps vs
  if any (either id (const False)) qs
    then pure (Just [])
    else if all (either not (const False)) qs
    then pure Nothing
    else do
      let ops = [gistOpFor (ikType k) | k <- ixKeys ix]
          leaves = [lf | e <- treeEntries (ixTree ix), Right lf <- [decodeGistLeaf ops (eKey e)]]
          gqs = [either (const QAll) id q | q <- qs]
          (keys, nodes, interior) = searchGist (fromMaybe (buildGist ops leaves) (ixGistTree ix)) gqs [strat | (strat, _, _) <- comps]
      case ixGistImage ix of
        Nothing -> pure ()
        Just (_, walk) -> either throwIO pure $ walk $ \raw -> do
          (bounds, rest) <- decodeGistLeaf ops raw
          if B.null rest
            then pure (and (zipWith3 descendComp bounds gqs [s | (s, _, _) <- comps]))
            else Left (corrupt "trailing GiST bound bytes")
      chargeN m (fromIntegral nodes * costPageRead)
      chargeN m (fromIntegral interior * costGistDescent)
      guard m
      pure (Just (dedupSorted (sortBy compare keys)))
  where
    dedupSorted xs = case xs of
      (a : b : rest) | a == b -> dedupSorted (b : rest)
      (a : rest) -> a : dedupSorted rest
      [] -> []

ginGather :: Meter -> Index -> Bool -> [GinArm] -> IO (Maybe [B.ByteString])
ginGather m ix True arms = do
  -- the combined AND (gin.md §4.4): an empty column empties the bound, a column the index cannot
  -- enumerate is left to the residual, every column falling back is the full scan
  qs <- mapM (\a -> unmetered m (exRun (gaOperand a) m) >>= \v -> pure (armQuery a v)) arms
  let isEmpty q = case q of GqEmpty -> True; _ -> False
      trees = [mapTreeTerms (tagged True (gaPos a)) tr | (a, q) <- zip arms qs, Just tr <- [queryTree q]]
  if any isEmpty qs
    then pure (Just [])
    else case trees of
      [] -> pure Nothing
      _ -> Just <$> gatherTree m (ixTree ix) (normalizeTree True trees)
ginGather m ix False arms = do
  qs <- mapM (\a -> unmetered m (exRun (gaOperand a) m) >>= \v -> pure (armQuery a v)) arms
  if any (\q -> case q of GqFull -> True; _ -> False) qs
    then pure Nothing
    else do
      let live = [mapTreeTerms (tagged multi (gaPos a)) tr | (a, q) <- zip arms qs, Just tr <- [queryTree q]]
      case live of
        [] -> pure (Just [])
        [tr] -> Just <$> gatherTree m (ixTree ix) tr
        _ -> Just <$> gatherUnion m (ixTree ix) live
  where
    multi = length (ixKeys ix) > 1

-- | A multi-arm gather (gin.md §6.3): every arm's terms first, in source order; one arm the index
-- cannot enumerate is the full scan; each arm gathers through its own index under its column tag,
-- and the candidates are the union.
ginGatherMulti :: Meter -> [(Index, GinArm)] -> IO (Maybe [B.ByteString])
ginGatherMulti m pairs = do
  qs <- mapM (\(_, a) -> unmetered m (exRun (gaOperand a) m) >>= \v -> pure (armQuery a v)) pairs
  if any (\q -> case q of GqFull -> True; _ -> False) qs
    then pure Nothing
    else do
      lists <- sequence [gatherTree m (ixTree ix) (mapTreeTerms (tagged (length (ixKeys ix) > 1) (gaPos a)) tr) | ((ix, a), q) <- zip pairs qs, Just tr <- [queryTree q]]
      pure (Just (S.toAscList (S.fromList (concat lists))))

armQuery :: GinArm -> Value -> GinQuery
armQuery a = ginQuery (gaOp a) (gaElem a)

-- | A GIN candidate priced from its column's term facts (statistics.md §6.1): scan rows, gin_entry,
-- and index pages; an OR of arms sums its arms (rows capped at the non-NULL rows), and any arm
-- without a term estimate keeps the structural default. A multi-column index's total entries sum
-- every key column's.
ginOverride :: Table -> Index -> Bool -> [GinArm] -> Maybe (Int64, Int64, Int64)
ginOverride t ix conj arms = do
  ests <- mapM armEst arms
  (cs0, _) <- case ests of
    (x : _) -> Just x
    [] -> Nothing
  let rows0 = foldl satAddE 0 [r | (_, (r, _)) <- ests]
      entries = foldl satAddE 0 [e | (_, (_, e)) <- ests]
      -- the combined AND folds in key order: the first column's rows, each later one scales them
      -- by its rows / N (statistics.md §6.1)
      andRows = foldl (\acc (cs, (r, _)) -> scaleC acc r (stRows cs)) (fst (snd (head ests))) (tail ests)
      rows
        | conj = andRows
        | length ests > 1 = min (stNonNull cs0) rows0
        | otherwise = rows0
      keyCols = [ikColumn k | k <- ixKeys ix, ikColumn k >= 0]
      total
        | length (ixKeys ix) > 1 = foldl satAddE 0 [tot | col <- keyCols, Just cs <- [columnStat t col], Just tot <- [ginTermTotal cs]]
        | otherwise = fromMaybe 0 (ginTermTotal cs0)
      nodes = fromIntegral (scanPageCount (ixTree ix))
      height = fromIntegral (treeHeight (ixTree ix))
      pages = if entries == 0 || nodes == 0 then 0 else max height (min nodes (Jed.Catalog.scaleCeil nodes entries (max 1 total)))
  pure (rows, entries, pages)
  where
    armEst a = do
      let k = ixKeys ix !! gaPos a
      cs <- columnStat t (ikColumn k)
      v <- ginOperandValue (gaOperand a)
      est <- ginTermEstimate cs (ginQuery (gaOp a) (gaElem a) v)
      pure (cs, est)
