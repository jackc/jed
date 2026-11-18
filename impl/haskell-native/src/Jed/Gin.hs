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
  , jsonbTerms
  , jsonKeyTerm
  , tagged
  , Mode (..)
  , gatherTerms
  , gatherUnion
  ) where

import Control.Exception (throwIO)
import Control.Monad (foldM, forM_, when)
import Data.Bits (shiftL, shiftR, (.&.), (.|.))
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
  DText s -> Just (escapeTerminated (B.take 128 (encode s)))
  DBytes b -> Just (escapeTerminated (B.take 128 b))
  DDec _ -> either (const Nothing) (Just . B.take 128) (encodeKey v)
  _ -> either (const Nothing) Just (encodeKey v)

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

arrayTerms :: Value -> [B.ByteString]
arrayTerms v = case vDatum v of
  DArray a -> S.toAscList (S.fromList [t | e <- arrElems a, Just t <- [elementTerm e]])
  _ -> []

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

-- | The union of several arms' candidates (an OR of GIN arms, §6.3), each gathered in order.
gatherUnion :: Meter -> Tree -> [(Mode, [B.ByteString])] -> IO [B.ByteString]
gatherUnion m tr arms = do
  lists <- mapM (\(md, ts) -> gatherTerms m tr md ts) arms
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
