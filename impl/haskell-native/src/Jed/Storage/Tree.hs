-- | The copy-on-write B+tree (format.md "The per-table data B+tree", "Fan-out"). Node boundaries
-- are a deterministic function of the key set and the mutation order: the split, evening-out,
-- merge and abandon rules here are a byte contract, and they decide every page_read cost.
--
-- Immutable Haskell data is the copy-on-write: an edit rebuilds the path it touches and shares the
-- rest.
module Jed.Storage.Tree
  ( Tree (..)
  , Node (..)
  , emptyTree
  , treeGet
  , treePut
  , treeRemove
  , treeEntries
  , treeRange
  , treeRangeRev
  , treeSize
  , treeHeight
  , scanPageCount
  , pointPageCount
  , rangePageCount
  , lastEntry
  , treeFromNode
  , nodeCount
  ) where

import qualified Data.ByteString as B
import Data.List (foldl')
import Jed.Error
import Jed.Storage.Leaf

data Node
  = Leaf !Int [Entry] -- ^ cached payload size, entries ascending
  | Inner !Int [B.ByteString] [Node] -- ^ cached payload size, separators, children

data Tree = Tree
  { tRoot :: Maybe Node
  , tCount :: !Int
  , tCapacity :: !Int -- ^ C = page_size − 16
  , tCodec :: LeafCodec
  }

emptyTree :: Int -> LeafCodec -> Tree
emptyTree pageSize codec = Tree Nothing 0 (pageSize - 16) codec

treeFromNode :: Tree -> Maybe Node -> Int -> Tree
treeFromNode t r n = t {tRoot = r, tCount = n}

treeSize :: Tree -> Int
treeSize = tCount

payload :: Node -> Int
payload (Leaf s _) = s
payload (Inner s _ _) = s

mkLeaf :: LeafCodec -> [Entry] -> Result Node
mkLeaf _ [] = Right (Leaf 0 [])
mkLeaf lc es = (\s -> Leaf s es) <$> leafPayloadSize lc es

mkInner :: [B.ByteString] -> [Node] -> Node
mkInner ks cs = Inner (8 * length ks + 4 + sum (map B.length ks)) ks cs

isLeaf :: Node -> Bool
isLeaf (Leaf _ _) = True
isLeaf _ = False

count :: Node -> Int
count (Leaf _ es) = length es
count (Inner _ ks _) = length ks

-- | Child index: partition_point(sep ≤ key) — a key equal to a separator goes right.
childIndex :: [B.ByteString] -> B.ByteString -> Int
childIndex ks key = length (takeWhile (<= key) ks)

-- | First separator ≥ key (an exclusive upper bound's last child).
sepLowerBound :: [B.ByteString] -> B.ByteString -> Int
sepLowerBound ks key = length (takeWhile (< key) ks)

lowerBound :: [Entry] -> B.ByteString -> Int
lowerBound es key = length (takeWhile (\e -> eKey e < key) es)

treeGet :: Tree -> B.ByteString -> Maybe Entry
treeGet t key = go =<< tRoot t
  where
    go (Leaf _ es) = case dropWhile (\e -> eKey e < key) es of
      (e : _) | eKey e == key -> Just e
      _ -> Nothing
    go (Inner _ ks cs) = go (cs !! childIndex ks key)

treeHeight :: Tree -> Int
treeHeight t = maybe 0 h (tRoot t)
  where
    h (Leaf _ _) = 1
    h (Inner _ _ cs) = 1 + h (head cs)

-- Splitting ---------------------------------------------------------------------------------------

splitAtN :: LeafCodec -> Node -> Int -> Result (Node, B.ByteString, Node)
splitAtN lc node at = case node of
  Leaf _ es -> do
    l <- mkLeaf lc (take at es)
    r <- mkLeaf lc (drop at es)
    Right (l, eKey (es !! at), r)
  Inner _ ks cs -> Right (mkInner (take at ks) (take (at + 1) cs), ks !! at, mkInner (drop (at + 1) ks) (drop (at + 1) cs))

-- | (chosen split point or -1, largest fitting left or -1) — format.md "Split point".
point :: LeafCodec -> Int -> Node -> Bool -> Result (Int, Int)
point lc capacity node rightEdge = do
  let n = count node
      (lo, hi) = if isLeaf node then (1, n - 1) else if n == 2 then (1, 1) else (1, n - 2)
      total = payload node
      sizeAt m left = do
        (l, _, r) <- splitAtN lc node m
        Right (payload (if left then l else r))
      -- first m in [lo,hi] satisfying a monotone predicate, by binary search
      search predicate = go lo hi (-1)
        where
          go a b ans
            | a > b = Right ans
            | otherwise = do
                let mid = a + (b - a) `div` 2
                ok <- predicate mid
                if ok then go a (mid - 1) mid else go (mid + 1) b ans
  if lo > hi
    then Right (-1, -1)
    else do
      minRight <- search (\m -> (<= capacity) <$> sizeAt m False)
      firstTooLarge <- search (\m -> (>= capacity + 1) <$> sizeAt m True)
      let maxLeft0 = if firstTooLarge < 0 then hi else firstTooLarge - 1
          maxLeft = if maxLeft0 < lo then -1 else maxLeft0
      if minRight < 0 || maxLeft < minRight
        then Right (-1, maxLeft)
        else
          if rightEdge
            then Right (maxLeft, maxLeft)
            else do
              b0 <- search (\m -> (>= (total + 1) `div` 2) <$> sizeAt m True)
              let balanced = if b0 < 0 then hi else b0
              Right (max minRight (min balanced maxLeft), maxLeft)

-- | Split an overflowing node into fitting nodes (two-way or multi-way), returning the nodes and the
-- separators handed up.
splitNode :: LeafCodec -> Int -> Node -> Int -> Result ([Node], [B.ByteString])
splitNode lc capacity node0 edited0 = go node0 edited0 [] []
  where
    go node edited nodes seps
      | payload node <= capacity = do
          case node of
            Leaf _ [] -> Left (featureNotSupported "empty split leaf")
            _ -> Right (reverse (node : nodes), reverse seps)
      | otherwise = do
          (chosen, largestLeft) <- point lc capacity node (edited == count node - 1)
          let at = if chosen >= 0 then chosen else largestLeft
          if at < 0
            then Left (featureNotSupported "record or separator exceeds page capacity")
            else do
              (l, sep, r) <- splitAtN lc node at
              if payload l > capacity
                then Left (featureNotSupported "left split exceeds page capacity")
                else do
                  let removed = if isLeaf node then at else at + 1
                      edited' = if edited < removed then -1 else edited - removed
                  go r edited' (l : nodes) (sep : seps)

mergeNodes :: LeafCodec -> Node -> Maybe B.ByteString -> Node -> Result Node
mergeNodes lc a sep b = case (a, b) of
  (Leaf _ x, Leaf _ y) -> mkLeaf lc (x ++ y)
  (Inner _ k1 c1, Inner _ k2 c2) -> Right (mkInner (k1 ++ maybe [] pure sep ++ k2) (c1 ++ c2))
  _ -> Left (corrupt' "mixed tree child heights")
  where
    corrupt' = sqlError "XX001"

-- Insert ------------------------------------------------------------------------------------------

data Step = Step {stNode :: Node, stChild :: Int}

descend :: Tree -> B.ByteString -> ([Step], Maybe Node)
descend t key = go (tRoot t) []
  where
    go Nothing path = (reverse path, Nothing)
    go (Just n@(Leaf _ _)) path = (reverse path, Just n)
    go (Just n@(Inner _ ks cs)) path = let i = childIndex ks key in go (Just (cs !! i)) (Step n i : path)

replaceAt :: Int -> a -> [a] -> [a]
replaceAt i x xs = take i xs ++ [x] ++ drop (i + 1) xs

-- | Insert or replace an entry (constraints are the caller's job).
treePut :: Tree -> Entry -> Result Tree
treePut t entry = do
  let lc = tCodec t
      cap = tCapacity t
      key = eKey entry
      (path, leaf) = descend t key
      rows0 = case leaf of Just (Leaf _ es) -> es; _ -> []
      at = lowerBound rows0 key
      replace = at < length rows0 && eKey (rows0 !! at) == key
      rows = if replace then replaceAt at entry rows0 else take at rows0 ++ [entry] ++ drop at rows0
  rebuilt0 <- mkLeaf lc rows
  let climb [] rebuilt edited = Right (rebuilt, edited)
      climb (Step parent ci : rest) rebuilt edited = do
        even' <-
          if isLeaf rebuilt && payload rebuilt > cap
            then evenWithSibling lc cap parent ci rebuilt edited
            else Right Nothing
        case even' of
          Just evened -> climb rest evened (-1)
          Nothing -> do
            (nodes, seps) <- splitNode lc cap rebuilt edited
            let Inner _ ks cs = parent
                cs' = take ci cs ++ nodes ++ drop (ci + 1) cs
                ks' = take ci ks ++ seps ++ drop ci ks
                edited' = if null seps then -1 else ci + length seps - 1
            climb rest (mkInner ks' cs') edited'
  (top, editedTop) <- climb (reverse path) rebuilt0 at
  root <- grow top editedTop
  Right t {tRoot = Just root, tCount = if replace then tCount t else tCount t + 1}
  where
    grow node edited
      | payload node <= tCapacity t = Right node
      | otherwise = do
          (nodes, seps) <- splitNode (tCodec t) (tCapacity t) node edited
          grow (mkInner seps nodes) (-1)

-- | Evening out an overflowing leaf with a sibling (format.md "Evening out with a sibling").
evenWithSibling :: LeafCodec -> Int -> Node -> Int -> Node -> Int -> Result (Maybe Node)
evenWithSibling lc cap parent index leaf edited = do
  let rightEdge = edited == count leaf - 1
      Inner _ ks cs = parent
  (own, _) <- point lc cap leaf rightEdge
  if own < 0
    then Right Nothing
    else tryCands [index + 1, if rightEdge then -1 else index - 1] ks cs
  where
    tryCands [] _ _ = Right Nothing
    tryCands (cand : rest) ks cs
      | cand < 0 || cand >= length cs = tryCands rest ks cs
      | otherwise = do
          let sib = cs !! cand
          if not (isLeaf sib)
            then Left (sqlError "XX001" "mixed tree child heights")
            else
              if payload sib > cap - cap `div` 8
                then tryCands rest ks cs
                else do
                  merged <- if cand > index then mergeNodes lc leaf Nothing sib else mergeNodes lc sib Nothing leaf
                  (chosen, _) <- point lc cap merged False
                  if chosen < 0
                    then tryCands rest ks cs
                    else do
                      (l, sep, r) <- splitAtN lc merged chosen
                      let left = min index cand
                      if payload parent - B.length (ks !! left) + B.length sep > cap
                        then tryCands rest ks cs
                        else Right (Just (mkInner (replaceAt left sep ks) (replaceAt (left + 1) r (replaceAt left l cs))))

-- Delete ------------------------------------------------------------------------------------------

treeRemove :: Tree -> B.ByteString -> Result Tree
treeRemove t key = case tRoot t of
  Nothing -> Right t
  Just _ -> do
    let lc = tCodec t
        cap = tCapacity t
        (path, leaf) = descend t key
        Just (Leaf _ rows0) = leaf
        at = lowerBound rows0 key
    if at == length rows0 || eKey (rows0 !! at) /= key
      then Right t
      else do
        let rows = take at rows0 ++ drop (at + 1) rows0
        rebuilt0 <- mkLeaf lc rows
        let climb [] rebuilt _ = Right rebuilt
            climb (Step parent ci : rest) rebuilt empty = do
              let Inner _ ks0 cs0 = parent
                  cs1 = replaceAt ci rebuilt cs0
              if empty && not (isLeaf rebuilt) && length cs1 > 1
                then do
                  let cs2 = take ci cs1 ++ drop (ci + 1) cs1
                      ki = min ci (length ks0 - 1)
                      ks2 = take ki ks0 ++ drop (ki + 1) ks0
                  climb rest (mkInner ks2 cs2) False
                else do
                  let parentNode = mkInner ks0 cs1
                  (ks', cs', empty') <-
                    if length cs1 > 1 && payload rebuilt < cap `div` 2
                      then do
                        let left = if ci + 1 < length cs1 then ci else ci - 1
                            a = cs1 !! left
                            b = cs1 !! (left + 1)
                        merged <- mergeNodes lc a (Just (ks0 !! left)) b
                        if payload merged <= cap
                          then Right (take left ks0 ++ drop (left + 1) ks0, replaceAt left merged (take (left + 1) cs1 ++ drop (left + 2) cs1), False)
                          else do
                            (chosen, _) <- point lc cap merged False
                            if chosen >= 0
                              then do
                                (l, sep, r) <- splitAtN lc merged chosen
                                if payload parentNode - B.length (ks0 !! left) + B.length sep <= cap
                                  then Right (replaceAt left sep ks0, replaceAt (left + 1) r (replaceAt left l cs1), False)
                                  else Right (ks0, cs1, False)
                              else Right (ks0, cs1, False)
                      else Right (ks0, cs1, empty && length cs1 <= 1)
                  climb rest (mkInner ks' cs') (empty' && length cs' <= 1)
        top <- climb (reverse path) rebuilt0 (null rows)
        let collapse n = case n of
              Inner _ [] [c] -> collapse c
              _ -> n
            root = collapse top
        case root of
          Leaf _ [] -> Right t {tRoot = Nothing, tCount = 0}
          _ -> Right t {tRoot = Just root, tCount = tCount t - 1}

-- Reading -----------------------------------------------------------------------------------------

treeEntries :: Tree -> [Entry]
treeEntries t = maybe [] go (tRoot t)
  where
    go (Leaf _ es) = es
    go (Inner _ _ cs) = concatMap go cs

lastEntry :: Tree -> Maybe Entry
lastEntry t = go =<< tRoot t
  where
    go (Leaf _ es) = if null es then Nothing else Just (last es)
    go (Inner _ _ cs) = go (last cs)

type Bound = Maybe (B.ByteString, Bool) -- ^ key, inclusive

emptyRange :: Bound -> Bound -> Bool
emptyRange (Just (l, li)) (Just (u, ui)) = l > u || (l == u && (not li || not ui))
emptyRange _ _ = False

-- | Entries within [lower, upper] in ascending key order.
treeRange :: Tree -> Bound -> Bound -> [Entry]
treeRange t lower upper
  | emptyRange lower upper = []
  | otherwise = takeWhile withinUpper (dropWhile belowLower (rangeFrom (tRoot t)))
  where
    belowLower e = case lower of
      Nothing -> False
      Just (l, inc) -> eKey e < l || (eKey e == l && not inc)
    withinUpper e = case upper of
      Nothing -> True
      Just (u, inc) -> eKey e < u || (eKey e == u && inc)
    rangeFrom Nothing = []
    rangeFrom (Just n) = go n
    go (Leaf _ es) = es
    go (Inner _ ks cs) =
      let first = maybe 0 (\(l, _) -> childIndex ks l) lower
       in concatMap go (drop first cs)

treeRangeRev :: Tree -> Bound -> Bound -> [Entry]
treeRangeRev t lower upper = reverse (treeRange t lower upper)

nodeCount :: Node -> Int
nodeCount (Leaf _ _) = 1
nodeCount (Inner _ _ cs) = 1 + sum (map nodeCount cs)

-- | A full scan touches every node (cost.md §3 page_read).
scanPageCount :: Tree -> Int
scanPageCount t = maybe 0 nodeCount (tRoot t)

-- | One root-to-leaf path.
pointPageCount :: Tree -> B.ByteString -> Int
pointPageCount t key = maybe 0 go (tRoot t)
  where
    go (Leaf _ _) = 1
    go (Inner _ ks cs) = 1 + go (cs !! childIndex ks key)

-- | Each visited interior and selected leaf once.
rangePageCount :: Tree -> Bound -> Bound -> Int
rangePageCount t lower upper
  | emptyRange lower upper = 0
  | otherwise = maybe 0 go (tRoot t)
  where
    go (Leaf _ _) = 1
    go (Inner _ ks cs) =
      let first = maybe 0 (\(l, _) -> childIndex ks l) lower
          lastI = case upper of
            Nothing -> length cs - 1
            Just (u, True) -> childIndex ks u
            Just (u, False) -> sepLowerBound ks u
       in 1 + sum [go (cs !! i) | i <- [first .. lastI]]

_unusedFold :: Int
_unusedFold = foldl' (+) 0 []
