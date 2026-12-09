-- | GIN inverted indexes (spec/design/gin.md): term extraction for the array operator class, the
-- posting-run entry layout (§4.5) with its greedy build and per-posting edits, and the metered
-- gather — mode ANY unions whole posting lists, mode ALL intersects them by the leaf-local
-- skip-scan of §6.2. The gather returns candidate storage keys in ascending order.
module Jed.Gin
  ( ginRunMax
  , encodeRun
  , decodeRun
  , ginInsert
  , ginRemove
  , ginBuild
  , elementTerm
  , arrayTerms
  , valueTerms
  , statTerms
  , emptyItem
  , jsonbTerms
  , jsonKeyTerm
  , tagged
  , scaleC
  , normalizeTree
  , Mode (..)
  , gatherTerms
  , gatherUnion
  , GinTree (..)
  , treeFromTerms
  , mapTreeTerms
  , gatherTree
  , jsonPathTree
  , GinQuery (..)
  , ginQuery
  , queryTree
  , elementEqual
  , ginTermEstimate
  , ginTermTotal
  ) where

import Control.Exception (throwIO)
import Control.Monad (foldM, forM_, when)
import Data.Bits (shiftL, shiftR, (.&.), (.|.))
import Data.Int (Int64)
import Data.Maybe (fromMaybe, isNothing)
import Jed.Decimal (decFromInteger, decToIntegerExact)
import Jed.Expr (ColStat (..), TermFacts (..))
import qualified Data.ByteString as B
import Data.List (sortBy)
import Data.Ord (comparing)
import qualified Data.Set as S
import Data.Word (Word8)
import Jed.Encoding (encodeKey)
import Jed.Error
import Jed.Gen.Costs
import Jed.JsonTypes
import Jed.Meter
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Cell (Row (..))
import Jed.Storage.Tree
import Jed.Types
import Jed.Utf8 (encode)
import Jed.Value

ginRunMax :: Int
ginRunMax = 64

corrupt :: SqlError
corrupt = sqlError "XX001" "a GIN posting run is malformed"

putVarint :: Int -> [Word8]
putVarint v
  | v < 0x80 = [fromIntegral v]
  | otherwise = fromIntegral (v .&. 0x7F .|. 0x80) : putVarint (v `shiftR` 7)

readVarint :: B.ByteString -> Int -> Maybe (Int, Int)
readVarint b = go 0 0
  where
    go acc sh at
      | at >= B.length b || sh > 28 = Nothing
      | otherwise =
          let x = fromIntegral (B.index b at) :: Int
              acc' = acc .|. ((x .&. 0x7F) `shiftL` sh)
           in if x .&. 0x80 == 0 then Just (acc', at + 1) else go acc' (sh + 7) (at + 1)

sharedPrefix :: B.ByteString -> B.ByteString -> Int
sharedPrefix a b = length (takeWhile id (B.zipWith (==) a b))

-- | term ‖ last ‖ body ‖ u16 BE len(body), the body front-coding every key but the last.
encodeRun :: B.ByteString -> [B.ByteString] -> B.ByteString
encodeRun term keys =
  let lst = last keys
      body = B.pack (go lst (init keys))
      go _ [] = []
      go prev (k : ks) =
        let s = sharedPrefix prev k
         in putVarint s ++ putVarint (B.length k - s) ++ B.unpack (B.drop s k) ++ go k ks
      n = B.length body
   in B.concat [term, lst, body, B.pack [fromIntegral (n `shiftR` 8), fromIntegral (n .&. 0xFF)]]

-- | The ascending storage keys of a run whose term is termLen bytes long.
decodeRun :: Int -> B.ByteString -> Either SqlError [B.ByteString]
decodeRun termLen run
  | n < termLen + 3 = Left corrupt
  | lastEnd <= termLen = Left corrupt
  | otherwise = do
      ks <- go [] 0
      when (not (null ks) && last ks >= lst) (Left corrupt)
      pure (ks ++ [lst])
  where
    n = B.length run
    bodyLen = fromIntegral (B.index run (n - 2)) * 256 + fromIntegral (B.index run (n - 1))
    bodyEnd = n - 2
    lastEnd = bodyEnd - bodyLen
    lst = B.take (lastEnd - termLen) (B.drop termLen run)
    body = B.take bodyLen (B.drop lastEnd run)
    go acc at
      | at >= B.length body = Right (reverse acc)
      | otherwise = case readVarint body at of
          Nothing -> Left corrupt
          Just (shared, at1) -> case readVarint body at1 of
            Nothing -> Left corrupt
            Just (suffix, at2) -> do
              let prev = case acc of
                    (p : _) -> p
                    [] -> lst
              when (shared > B.length prev || at2 + suffix > B.length body || shared + suffix == 0) (Left corrupt)
              let k = B.append (B.take shared prev) (B.take suffix (B.drop at2 body))
              when (case acc of (p : _) -> p >= k; [] -> False) (Left corrupt)
              go (k : acc) (at2 + suffix)

-- | Greedy packing for a from-scratch build: a run takes each next key while it stays within 64 bytes.
packRuns :: B.ByteString -> [B.ByteString] -> [B.ByteString]
packRuns _ [] = []
packRuns term (k : ks) = grow [k] ks
  where
    grow acc rest = case rest of
      (x : xs) | B.length (encodeRun term (reverse (x : acc))) <= ginRunMax -> grow (x : acc) xs
      _ -> encodeRun term (reverse acc) : packRuns term rest

-- | One run when it fits, else the first ceil(n/2) keys and the rest, each split again.
splitRuns :: B.ByteString -> [B.ByteString] -> [B.ByteString]
splitRuns term keys
  | B.length run <= ginRunMax || length keys == 1 = [run]
  | otherwise = let mid = (length keys + 1) `div` 2 in splitRuns term (take mid keys) ++ splitRuns term (drop mid keys)
  where
    run = encodeRun term keys

successorOf :: B.ByteString -> Maybe B.ByteString
successorOf p = case B.findIndexEnd (/= 255) p of
  Nothing -> Nothing
  Just i -> Just (B.snoc (B.take i p) (B.index p i + 1))

termUpper :: B.ByteString -> Maybe (B.ByteString, Bool)
termUpper term = fmap (\s -> (s, False)) (successorOf term)

termRuns :: Tree -> B.ByteString -> [Entry]
termRuns tr term = treeRange tr (Just (term, True)) (termUpper term)

runAtOrAfter :: Tree -> B.ByteString -> B.ByteString -> Maybe B.ByteString
runAtOrAfter tr term key = case treeRange tr (Just (B.append term key, True)) (termUpper term) of
  (e : _) -> Just (eKey e)
  [] -> Nothing

runBefore :: Tree -> B.ByteString -> B.ByteString -> Maybe B.ByteString
runBefore tr term key = case treeRange tr (Just (term, True)) (Just (B.append term key, False)) of
  [] -> Nothing
  es -> Just (eKey (last es))

replaceRun :: Tree -> B.ByteString -> [B.ByteString] -> Either SqlError Tree
replaceRun tr old runs = do
  t1 <- treeRemove tr old
  foldM (\t r -> treePut t (Entry r (Row []))) t1 runs

-- | Add the posting (term, key): the run at or after term ‖ key takes it (split when it outgrows the
-- limit); a key above every run joins the term's last run when that still fits, else starts a run.
ginInsert :: Tree -> B.ByteString -> B.ByteString -> Either SqlError Tree
ginInsert tr term key = case runAtOrAfter tr term key of
  Just run -> do
    keys <- decodeRun (B.length term) run
    if key `elem` keys
      then Right tr
      else replaceRun tr run (splitRuns term (S.toAscList (S.insert key (S.fromList keys))))
  Nothing -> case runBefore tr term key of
    Just prev -> do
      keys <- decodeRun (B.length term) prev
      let grown = encodeRun term (keys ++ [key])
      if B.length grown <= ginRunMax then replaceRun tr prev [grown] else treePut tr (Entry (encodeRun term [key]) (Row []))
    Nothing -> treePut tr (Entry (encodeRun term [key]) (Row []))

-- | Remove the posting (term, key): its run loses the key; an emptied run is deleted.
ginRemove :: Tree -> B.ByteString -> B.ByteString -> Either SqlError Tree
ginRemove tr term key = case runAtOrAfter tr term key of
  Nothing -> Right tr
  Just run -> do
    keys <- decodeRun (B.length term) run
    if key `notElem` keys
      then Right tr
      else
        let rest = filter (/= key) keys
         in replaceRun tr run (if null rest then [] else splitRuns term rest)

-- | Fill an empty tree from the complete (term, storage key) posting set, sorted by term then key.
ginBuild :: Tree -> [(B.ByteString, B.ByteString)] -> Either SqlError Tree
ginBuild tr0 postings = foldM put tr0 (concatMap runsOf (groups sorted))
  where
    sorted = S.toAscList (S.fromList [(B.append t k, (t, k)) | (t, k) <- postings])
    groups [] = []
    groups ((_, (t, k)) : rest) =
      let (same, others) = span (\(_, (t', _)) -> t' == t) rest
       in (t, k : map (snd . snd) same) : groups others
    runsOf (t, ks) = packRuns t ks
    put tr r = treePut tr (Entry r (Row []))

-- Terms ------------------------------------------------------------------------------------------

escapeTerminated :: B.ByteString -> B.ByteString
escapeTerminated bs = B.append (B.concatMap (\b -> if b == 0 then B.pack [0, 255] else B.singleton b) bs) (B.pack [0, 1])

-- | An array element's term (gin.md §4, §4.2, §4.3): the element type's key encoding, with text and
-- bytea cut to their first 128 bytes and a decimal key to its first 128 bytes.
elementTerm :: Value -> Maybe B.ByteString
elementTerm v = case vDatum v of
  DNull -> Nothing
  DText s | tKind (vType v) == KBpchar -> Just (escapeTerminated (B.take 128 (encode (cmpText v))))
  DText s | tKind (vType v) /= KEnum -> Just (escapeTerminated (B.take 128 (encode s)))
  -- a host element's term is its class's key (host-types.md §4): a bytes(n) body raw, as uuid's;
  -- a varbytes body (its custom key) escape-terminated, as bytea's
  DBytes b | isFixedBytesHost (vType v) -> Just (B.take 128 b)
  DBytes b -> Just (escapeTerminated (B.take 128 (hostKeyBody (vType v) b)))
  -- decimal, enum, composite and jsonb keys keep their first 128 bytes (gin.md §4.3, §4.6)
  _ -> either (const Nothing) (Just . B.take 128) (encodeKey v)

-- | The distinct non-NULL element terms of an array value, byte-ordered.
-- | A GIN-indexed value's term set: array elements, or a jsonb document's jsonb_ops terms.
valueTerms :: Value -> [B.ByteString]
valueTerms v = case vDatum v of
  DJsonb j -> jsonbTerms j
  _ -> arrayTerms v

-- | jsonb_ops terms (gin.md §2.1, §4.1): a key term per object key and per string array element
-- (a top-level string included), a value term per other scalar; distinct, byte-ordered.
jsonbTerms :: Json -> [B.ByteString]
jsonbTerms j = S.toAscList (S.fromList (top j))
  where
    top x = case x of
      JObject ms -> obj ms
      JArray xs -> arr xs
      JString str -> [jsonKeyTerm str]
      _ -> [scalarTerm x]
    obj ms = concat [jsonKeyTerm k : member v | (k, v) <- ms]
    member v = case v of
      JObject ms -> obj ms
      JArray xs -> arr xs
      _ -> [scalarTerm v]
    arr xs = concatMap element xs
    element e = case e of
      JString str -> [jsonKeyTerm str]
      JObject ms -> obj ms
      JArray ys -> arr ys
      _ -> [scalarTerm e]

-- | A jsonb_ops key term (flag 0x01).
jsonKeyTerm :: String -> B.ByteString
jsonKeyTerm str = termWithBody 0x01 (encode str)

scalarTerm :: Json -> B.ByteString
scalarTerm x = case x of
  JNull -> B.singleton 0x02
  JBool b -> B.pack [0x03, if b then 1 else 0]
  JNumber d -> termWithBody 0x04 (either (const B.empty) id (encodeKey (Value tDecimal (DDec d))))
  JString str -> termWithBody 0x05 (encode str)
  _ -> B.empty

-- | flag ‖ text-terminated-escape body of at most 128 source bytes (0x10 marks truncation).
termWithBody :: Word8 -> B.ByteString -> B.ByteString
termWithBody flag src =
  let truncated = B.length src > 128
      body = B.take 128 src
      escaped = B.concatMap (\w -> if w == 0 then B.pack [0, 0xFF] else B.singleton w) body
   in B.cons (if truncated then flag .|. 0x10 else flag) (escaped `B.append` B.pack [0, 1])

-- | An array value's posting prefixes (gin.md §4, format v64): the category byte 0x00 before each
-- distinct element term, or the empty item 0x02 alone for an array with no element.
arrayTerms :: Value -> [B.ByteString]
arrayTerms v = case vDatum v of
  DArray a
    | null (arrElems a) -> [emptyItem]
    | otherwise -> map (B.cons 0x00) (bareArrayTerms v)
  _ -> []

-- | The empty item (PostgreSQL's GIN_CAT_EMPTY_ITEM).
emptyItem :: B.ByteString
emptyItem = B.singleton 0x02

-- | The bare element terms an array carries (what ANALYZE counts, statistics.md §4.5).
bareArrayTerms :: Value -> [B.ByteString]
bareArrayTerms v = case vDatum v of
  DArray a -> S.toAscList (S.fromList [t | e <- arrElems a, Just t <- [elementTerm e]])
  _ -> []

-- | A GIN-indexed value's opclass terms as statistics count them (no category byte).
statTerms :: Value -> [B.ByteString]
statTerms v = case vDatum v of
  DJsonb j -> jsonbTerms j
  _ -> bareArrayTerms v

-- | A multi-column index prefixes each term with its key position (gin.md §4.4).
tagged :: Bool -> Int -> B.ByteString -> B.ByteString
tagged multi pos t = if multi then B.cons (fromIntegral pos) t else t

-- The gather (gin.md §6, §6.2) ------------------------------------------------------------------

data Mode = ModeAll | ModeAny
  deriving (Eq, Show)

chargePages :: Meter -> Int -> IO ()
chargePages m n = when (n > 0) (chargeN m (fromIntegral n * costPageRead)) >> guard m

chargeEntries :: Meter -> Int -> IO ()
chargeEntries m n = when (n > 0) (chargeN m (fromIntegral n * costGinEntry)) >> guard m

postingsOf :: B.ByteString -> [Entry] -> IO [B.ByteString]
postingsOf term runs = concat <$> mapM (\e -> either throwIO pure (decodeRun (B.length term) (eKey e))) runs

-- | Read one term's whole posting list, charging its overlap nodes and one gin_entry per posting.
readWhole :: Meter -> Tree -> B.ByteString -> IO [B.ByteString]
readWhole m tr term = do
  chargePages m (rangePageCount tr (Just (term, True)) (termUpper term))
  ks <- postingsOf term (termRuns tr term)
  chargeEntries m (length ks)
  pure ks

-- | The candidate storage keys of one strategy's terms under its mode, ascending.
gatherTerms :: Meter -> Tree -> Mode -> [B.ByteString] -> IO [B.ByteString]
gatherTerms m tr mode terms0 = case (mode, distinct) of
  (_, []) -> pure []
  (ModeAny, ts) -> do
    lists <- mapM (readWhole m tr) ts
    pure (S.toAscList (S.fromList (concat lists)))
  (ModeAll, [t]) -> readWhole m tr t
  (ModeAll, ts) -> skipScan m tr ts
  where
    distinct = S.toAscList (S.fromList terms0)

-- Query trees (gin.md §2.2) ----------------------------------------------------------------------

-- | A normalized GIN query tree: a term, or an AND (True) / OR (False) node holding its distinct
-- leaf terms in byte order and its non-leaf children in extraction order.
data GinTree = GTerm B.ByteString | GNode Bool [B.ByteString] [GinTree]
  deriving (Eq, Show)

-- | Nested nodes of one kind splice into their parent; a lone leaf or lone child is the node.
normalizeTree :: Bool -> [GinTree] -> GinTree
normalizeTree isAnd nodes =
  let parts = map split nodes
      leaves = S.toAscList (S.fromList (concatMap fst parts))
      rest = concatMap snd parts
   in case (leaves, rest) of
        ([t], []) -> GTerm t
        ([], [c]) -> c
        _ -> GNode isAnd leaves rest
  where
    split n = case n of
      GTerm t -> ([t], [])
      GNode k ls cs | k == isAnd -> (ls, cs)
      _ -> ([], [n])

-- | A strategy's flat term set: mode ALL an AND of terms, mode ANY an OR.
treeFromTerms :: Mode -> [B.ByteString] -> GinTree
treeFromTerms md ts = normalizeTree (md == ModeAll) (map GTerm ts)

mapTreeTerms :: (B.ByteString -> B.ByteString) -> GinTree -> GinTree
mapTreeTerms f t = case t of
  GTerm x -> GTerm (f x)
  GNode k ls cs -> GNode k (map f ls) (map (mapTreeTerms f) cs)

-- | The candidates of a tree (gin.md §2.2 "Evaluation"): an OR unions its leaves' lists then its
-- children's candidates; an AND skip-scans its leaves (or starts from its first child) and
-- intersects each following child in order, stopping once nothing survives.
gatherTree :: Meter -> Tree -> GinTree -> IO [B.ByteString]
gatherTree m tr t = case t of
  GTerm x -> readWhole m tr x
  GNode False ls cs -> do
    a <- gatherTerms m tr ModeAny ls
    bs <- mapM (gatherTree m tr) cs
    pure (S.toAscList (S.fromList (concat (a : bs))))
  GNode True ls cs -> do
    (start, more) <- case (ls, cs) of
      ([], c : cs') -> (\x -> (x, cs')) <$> gatherTree m tr c
      _ -> (\x -> (x, cs)) <$> gatherTerms m tr ModeAll ls
    foldM
      ( \cands c ->
          if null cands
            then pure []
            else do
              ks <- gatherTree m tr c
              let set = S.fromList ks
              pure [k | k <- cands, S.member k set]
      )
      start
      more

-- jsonpath extraction (gin.md §2.2, PostgreSQL's extract_jsp_query) ------------------------------

data PathItem = PiKey B.ByteString | PiAnyKey | PiAnyArray | PiIndexArray | PiAny

-- | An extracted node before normalization.
data JNode = JTerm B.ByteString | JAnd [JNode] | JOr [JNode]

toTree :: JNode -> GinTree
toTree n = case n of
  JTerm x -> GTerm x
  JAnd cs -> normalizeTree True (map toTree cs)
  JOr cs -> normalizeTree False (map toTree cs)

-- | The jsonb_ops tree of a jsonpath under @? (True) or @@; Nothing is the full-scan fallback.
jsonPathTree :: Bool -> JsonPath -> Maybe GinTree
jsonPathTree exists jp = toTree <$> case (exists, jpBody jp) of
  (True, BodyExpr e) -> pathExpr lax [] e Nothing
  (False, BodyPred p) -> boolExpr lax [] p False
  _ -> Nothing
  where
    lax = not (jpStrict jp)

-- | PostgreSQL's extract_jsp_bool_expr, with gin.md §9's sound De Morgan rule under `!`.
boolExpr :: Bool -> [PathItem] -> JPPred -> Bool -> Maybe JNode
boolExpr lax path p neg = case p of
  PAnd a b -> both (not neg) a b
  POr a b -> both neg a b
  PNot a -> boolExpr lax path a (not neg)
  PExists e
    | neg -> Nothing
    | otherwise -> pathExpr lax path e Nothing
  PCmp "==" a b
    | neg -> Nothing
    | Just sc <- scalarOf a -> pathExpr lax path b (Just sc)
    | Just sc <- scalarOf b -> pathExpr lax path a (Just sc)
  _ -> Nothing
  where
    both isAnd a b =
      let l = boolExpr lax path a neg
          r = boolExpr lax path b neg
       in case (l, r) of
            (Just x, Just y) -> Just (if isAnd then JAnd [x, y] else JOr [x, y])
            (Just x, Nothing) | isAnd -> Just x
            (Nothing, Just y) | isAnd -> Just y
            _ -> Nothing
    scalarOf e = case e of
      JPLit j -> Just j
      _ -> Nothing

pathExpr :: Bool -> [PathItem] -> JPExpr -> Maybe Json -> Maybe JNode
pathExpr lax outer e scalar = case pathNodes lax outer e scalar of
  [] -> Nothing
  [n] -> Just n
  ns -> Just (JAnd ns)

-- | Walk the accessors, extracting each filter; an accessor the opclass cannot follow ends the walk
-- with the filter nodes so far. A complete walk with a scalar adds a key term per `.key` (last
-- first) and the scalar's term.
pathNodes :: Bool -> [PathItem] -> JPExpr -> Maybe Json -> [JNode]
pathNodes lax outer expr scalar = case expr of
  JPParen x -> pathNodes lax outer x scalar
  JPRoot -> go [] [] []
  JPCurrent -> go outer [] []
  JPPath JPRoot accs -> go [] [] accs
  JPPath JPCurrent accs -> go outer [] accs
  _ -> []
  where
    go path nodes accs = case accs of
      [] -> finish path (reverse nodes)
      a : rest -> case a of
        AFilter p -> go path (maybe nodes (: nodes) (boolExpr lax path p False)) rest
        AMember k -> go (path ++ [PiKey (jsonKeyTerm k)]) nodes rest
        AWildMember -> go (path ++ [PiAnyKey]) nodes rest
        AWildElem -> go (path ++ [PiAnyArray]) nodes rest
        ASubs _ -> go (path ++ [PiIndexArray]) nodes rest
        AAny _ _ -> go (path ++ [PiAny]) nodes rest
        _ -> reverse nodes
    finish path nodes = case scalar of
      Nothing -> nodes
      Just sc ->
        let keys = [JTerm k | PiKey k <- reverse path]
            lastItem = if null path then Nothing else Just (last path)
            (either', asKey) = case sc of
              JString _
                | lax || null path -> (True, False)
                | otherwise -> case lastItem of
                    Just PiAnyArray -> (False, True)
                    Just PiIndexArray -> (False, True)
                    Just PiAny -> (True, False)
                    _ -> (False, False)
              _ -> (False, False)
            scalarNode = case sc of
              JString str
                | either' -> JOr [JTerm (jsonKeyTerm str), JTerm (scalarTerm sc)]
                | asKey -> JTerm (jsonKeyTerm str)
              _ -> JTerm (scalarTerm sc)
         in nodes ++ keys ++ [scalarNode]

-- | The union of several arms' candidates (an OR of GIN arms, §6.3), each gathered in order.
gatherUnion :: Meter -> Tree -> [GinTree] -> IO [B.ByteString]
gatherUnion m tr arms = do
  lists <- mapM (gatherTree m tr) arms
  pure (S.toAscList (S.fromList (concat lists)))

data Probe = Probe {pTerm :: B.ByteString, pSpan :: Int, pPeek :: Maybe [Entry]}

skipScan :: Meter -> Tree -> [B.ByteString] -> IO [B.ByteString]
skipScan m tr terms = do
  let height = treeHeight tr
  probes <- mapM (\t -> do
      let sp = rangePageCount tr (Just (t, True)) (termUpper t)
      if sp == height
        then do
          chargePages m sp
          pure (Probe t sp (Just (termRuns tr t)))
        else pure (Probe t sp Nothing)) terms
  let measure p = case pPeek p of
        Just runs -> (pSpan p, 0 :: Int, length runs, sum (map (B.length . eKey) runs), pTerm p)
        Nothing -> (pSpan p, 1, 0, 0, pTerm p)
      ordered = sortBy (comparing measure) probes
      driver = head ordered
  cands0 <- case pPeek driver of
    Just runs -> do
      ks <- postingsOf (pTerm driver) runs
      chargeEntries m (length ks)
      pure ks
    Nothing -> readWhole m tr (pTerm driver)
  foldM (\cands p -> if null cands then pure [] else probeTerm m tr height (pTerm p) cands) cands0 (tail ordered)

-- | Probe one term at the surviving candidates by leaf groups (§6.2 step 3).
probeTerm :: Meter -> Tree -> Int -> B.ByteString -> [B.ByteString] -> IO [B.ByteString]
probeTerm m tr height term = go []
  where
    at c = B.append term c
    go acc [] = pure (reverse acc)
    go acc cs@(c0 : _) = do
      let grp = extend [c0] (tail cs)
          rest = drop (length grp) cs
          cj = last grp
          endKey = maybe (at cj) id (runAtOrAfter tr term cj)
      chargePages m (rangePageCount tr (Just (at c0, True)) (Just (endKey, True)))
      chargeEntries m (length grp)
      hits <- mapM present grp
      go (reverse [c | (c, True) <- zip grp hits] ++ acc) rest
    extend grp [] = grp
    extend grp (c : cs)
      | rangePageCount tr (Just (at (head grp), True)) (Just (at c, True)) == height = extend (grp ++ [c]) cs
      | otherwise = grp
    present c = case runAtOrAfter tr term c of
      Nothing -> pure False
      Just run -> either throwIO (pure . elem c) (decodeRun (B.length term) run)

_unusedGin :: (Value -> SqlType, [Int])
_unusedGin = (vType, [])

-- Query extraction (gin.md §6 step 1) -------------------------------------------------------------

data GinQuery = GqEmpty | GqFull | GqTerms Mode [B.ByteString] | GqTree GinTree

queryTree :: GinQuery -> Maybe GinTree
queryTree q = case q of
  GqTerms md ts -> Just (treeFromTerms md ts)
  GqTree t -> Just t
  _ -> Nothing

-- | The query of one strategy (gin.md §2, §2.1, §2.2, §6 step 1): the operator, the indexed
-- column's type (jsonb for jsonb_ops, an array for array_ops), and the operand's value.
ginQuery :: String -> SqlType -> Value -> GinQuery
ginQuery op ct v
  | isNull v = GqEmpty
  | tKind ct == KJsonb = case (op, vDatum v) of
      ("@>", DJsonb q) -> case jsonbTerms q of
        [] -> GqFull
        ts -> GqTerms ModeAll ts
      ("?", DText key) -> GqTerms ModeAll [jsonKeyTerm key]
      ("?|", DArray arr) -> case [jsonKeyTerm key | x <- arrElems arr, DText key <- [vDatum x]] of
        [] -> GqEmpty
        ts -> GqTerms ModeAny ts
      (o, DJsonpath p) | o `elem` ["@?", "@@"] -> maybe GqFull GqTree (jsonPathTree (o == "@?") p)
      ("?&", DArray arr) -> case [jsonKeyTerm key | x <- arrElems arr, DText key <- [vDatum x]] of
        [] -> GqFull
        ts -> GqTerms ModeAll ts
      _ -> GqFull
  | otherwise = case op of
      -- an anonymous record keys as the stored element only when every field is of the field's
      -- type (an integer within its width); otherwise the full scan, the residual decides (§4.6)
      "=any" | DRow fs <- vDatum v, tKind et == KComposite -> case recordAs fs of
        Just r -> maybe GqFull (\t -> GqTerms ModeAll [cat t]) (elementTerm r)
        Nothing -> GqFull
      "=any" -> maybe GqEmpty (\t -> GqTerms ModeAll [cat t]) (toElem v >>= elementTerm)
      "&&" -> case [cat t | e <- elems, not (isNull e), Just t <- [toElem e >>= elementTerm]] of
        [] -> GqEmpty
        ts -> GqTerms ModeAny ts
      "@>"
        | any isNull elems -> GqEmpty
        | otherwise -> terms
      -- contained-by: Q's element terms plus the empty item, a superset rechecked (gin.md §2)
      "<@" -> GqTerms ModeAny (S.toAscList (S.fromList [cat t | e <- nonNull, Just t <- [toElem e >>= elementTerm]]) ++ [emptyItem])
      -- '{}' equals exactly the rows holding an empty array
      "=" | null elems -> GqTerms ModeAll [emptyItem]
      _ -> terms
  where
    elems = case vDatum v of
      DArray arr -> arrElems arr
      _ -> []
    nonNull = filter (not . isNull) elems
    converted = map toElem nonNull
    terms
      | any isNothing converted = GqEmpty
      | null nonNull = GqFull
      | otherwise = GqTerms ModeAll [cat t | Just e <- converted, Just t <- [elementTerm e]]
    toElem x = elementEqual x et
    cat = B.cons 0x00
    et = fromMaybe tUnknown (tElement ct)
    recordAs fs
      | length fs /= length (tFields et) = Nothing
      | otherwise = Value et . DRow <$> sequence (zipWith fieldAs fs (map fieldType (tFields et)))
    fieldAs x ft
      | isNull x = Just x {vType = ft}
      | isInteger ft && isInteger (vType x) = case vDatum x of
          DInt i | toInteger i >= ginIntMin ft && toInteger i <= ginIntMax ft -> Just (Value ft (DInt i))
          _ -> Nothing
      | tKind (vType x) == tKind ft = Just x {vType = ft}
      | otherwise = Nothing

-- | A value's exact equal in the element type (gin.md §2 float/numeric terms).
elementEqual :: Value -> SqlType -> Maybe Value
elementEqual v ty = case vDatum v of
  DNull -> Nothing
  DInt i
    | isInteger ty -> if toInteger i >= ginIntMin ty && toInteger i <= ginIntMax ty then Just (Value ty (DInt i)) else Nothing
    | tKind ty == KDecimal -> Just (Value ty (DDec (decFromInteger (toInteger i))))
  DDec d
    | isInteger ty -> case decToIntegerExact d of
        Right n | n >= ginIntMin ty && n <= ginIntMax ty -> Just (Value ty (DInt (fromInteger n)))
        _ -> Nothing
  DFloat f
    | tKind ty == KF32 ->
        let n = realToFrac (realToFrac f :: Float) :: Double
         in if n == f || isNaN f then Just (Value ty (DFloat n)) else Nothing
    | tKind ty == KF64 -> Just (Value ty (DFloat f))
  _ -> Just v {vType = ty}

ginIntMin, ginIntMax :: SqlType -> Integer
ginIntMin t = case tKind t of
  KI16 -> -32768
  KI32 -> -2147483648
  _ -> toInteger (minBound :: Int64)
ginIntMax t = case tKind t of
  KI16 -> 32767
  KI32 -> 2147483647
  _ -> toInteger (maxBound :: Int64)

-- Term-statistics estimate (statistics.md §6.1) ------------------------------------------------

-- | ceil(n × num / den), 0 when any factor is non-positive.
scaleC :: Int64 -> Int64 -> Int64 -> Int64
scaleC n num den
  | n <= 0 || num <= 0 || den <= 0 = 0
  | otherwise = fromInteger (min (toInteger (maxBound :: Int64)) ((toInteger n * toInteger num + toInteger den - 1) `div` toInteger den))

satAdd64 :: Int64 -> Int64 -> Int64
satAdd64 a b = if a > maxBound - b then maxBound else a + b

-- | A column's estimated total term occurrences at its current row count.
ginTermTotal :: ColStat -> Maybe Int64
ginTermTotal cs = (\tf -> scaleC (stRows cs) (tfOccurrences tf) (tfAnalyzed tf)) <$> stTerms cs

-- | A GIN query's (rows, gin_entry) estimate from the column's term facts; Nothing when the column
-- has none or the query is the full-scan fallback.
ginTermEstimate :: ColStat -> GinQuery -> Maybe (Int64, Int64)
ginTermEstimate cs q0 = do
  tf <- stTerms cs
  -- an array_ops prefix's term is its element key; the empty item has no term estimate
  q <- if tKind (stType cs) == KJsonb then Just q0 else case q0 of
    GqTerms md ts
      | emptyItem `elem` ts -> Nothing
      | otherwise -> Just (GqTerms md (map (B.drop 1) ts))
    other -> Just other
  let n = stRows cs
      nonnull = stNonNull cs
      termRows t
        | nonnull == 0 = 0
        | Just c <- lookup t (tfEntries tf) = min (scaleC n c (tfAnalyzed tf)) nonnull
        | tfUntracked tf == 0 && not (tfStale tf) = 0
        | otherwise =
            let half = tfUntracked tf `div` 2 + tfUntracked tf `mod` 2
             in max 1 (min (scaleC n half (tfAnalyzed tf)) nonnull)
      est t = case t of
        GTerm x -> let r = termRows x in (r, r)
        GNode False ls cs' ->
          let parts = [(termRows x, termRows x) | x <- ls] ++ map est cs'
           in (min nonnull (foldl satAdd64 0 (map fst parts)), foldl satAdd64 0 (map snd parts))
        GNode True ls cs' ->
          let priced = sortBy (\(r1, t1) (r2, t2) -> compare r1 r2 <> compare t1 t2) [(termRows x, x) | x <- ls]
              (start, rest) = case (priced, cs') of
                ((r1, _) : more, _) -> (foldl (\(rows, ent) (r, _) -> (scaleC rows r n, satAdd64 ent rows)) (r1, r1) more, cs')
                ([], c : more) -> (est c, more)
                ([], []) -> ((0, 0), [])
           in foldl (\(rows, ent) c -> let (r, e) = est c in (scaleC rows r n, satAdd64 ent e)) start rest
  case q of
    GqEmpty -> Just (0, 0)
    GqFull -> Nothing
    _ -> est <$> queryTree q
