-- | FOREIGN KEY constraints (spec/design/constraints.md §6): resolution at CREATE/ALTER TABLE,
-- the child-side existence probe into the parent's primary key or unique index, the parent-side
-- reverse match through a usable child key (or the metered full-scan fallback), and the keyed
-- target gather a generated referential action scans. The action orchestration itself lives with
-- the DML executor, which owns the row pipeline.
module Jed.ForeignKey
  ( actionCode
  , resolveForeignKey
  , fkEqual
  , childTuple
  , tupleComplete
  , matchFullViolated
  , parentHas
  , tupleKey
  , referencers
  , childReferences
  , keyedGather
  , fkInsertViolation
  , fkDeleteViolation
  , fksOnIndex
  , fksOnPrimaryKey
  , dropForeignKeys
  , comparablePair
  ) where

import Control.Exception (throwIO)
import Control.Monad (forM, forM_, unless, when)
import qualified Data.ByteString as B
import Data.List (nub, sort, sortOn)
import qualified Data.Map.Strict as M
import Data.Maybe (isJust, isNothing)
import qualified Data.Set as S
import Jed.Ast (Constraint (..), Name)
import Jed.Access (indexEntryStorageKey)
import Jed.Catalog
import Jed.Decimal (decFromInteger, decToIntegerExact)
import Jed.Encoding (encodeKey, encodeOrderedSlot, fixedWidth)
import Jed.Error
import Jed.Gen.Costs
import Jed.Meter
import Jed.Storage.Leaf (Entry (..))
import Jed.Storage.Cell (rowValues)
import Jed.Storage.Tree
import Jed.Types
import Jed.Value
import Jed.Utf8 (encode)

-- | The catalog action code (format.md: NO ACTION 0, RESTRICT 1, CASCADE 2, SET NULL 3, SET DEFAULT 4).
actionCode :: String -> Int
actionCode a = case a of
  "restrict" -> 1
  "cascade" -> 2
  "set_null" -> 3
  "set_default" -> 4
  _ -> 0

quoted :: String -> String
quoted n = "\"" ++ n ++ "\""

-- | Resolve one FOREIGN KEY constraint of table @t@ (in progress, so a self-reference sees its own
-- columns and keys) against @snap@ (§6.2). @taken@ is the table's constraint namespace so far and
-- @schemaTaken@ the schema's other constraint names, for the derived-name walk.
resolveForeignKey :: Snapshot -> Table -> [Name] -> [Name] -> Constraint -> IO ForeignKey
resolveForeignKey snap t taken schemaTaken c = do
  let cols = tblColumns t
      name = tblName t
  local <- forM (conColumns c) $ \n -> case lookup n (zip (map colName cols) [0 ..]) of
    Just i -> pure i
    Nothing -> throwIO (undefinedColumn ("column " ++ quoted n ++ " named in key does not exist"))
  forM_ (zip [0 :: Int ..] (conColumns c)) $ \(i, n) ->
    when (n `elem` take i (conColumns c)) $ throwIO (sqlError "42701" ("column " ++ quoted n ++ " appears twice in foreign key constraint"))
  pname <- case conReference c of
    Just qn
      | length qn > 1 && head qn `notElem` ["main", "temp"] && head qn `notElem` snAttached snap ->
          throwIO (undefinedTable ("database \"" ++ head qn ++ "\" is not attached"))
      | length qn > 1 && head qn `notElem` ["main", "temp"] ->
          throwIO (featureNotSupported "a foreign key may not reference a table in another database")
      -- main.x names a persistent table, temp.x a temporary one
      | [q, n] <- qn, Just p <- lookupTable snap n, tblTemp p /= (q == "temp") ->
          throwIO (undefinedTable ("relation \"" ++ q ++ "." ++ n ++ "\" does not exist"))
      | otherwise -> pure (last qn)
    Nothing -> throwIO (sqlError "XX000" "foreign key without a referenced table")
  parent <-
    if pname == name
      then pure t
      else case lookupTable snap pname of
        Just _ | isMatview snap pname -> throwIO (sqlError "42809" ("referenced relation " ++ quoted pname ++ " is not a table"))
        Just p -> pure p
        Nothing
          | M.member pname (snViews snap) -> throwIO (sqlError "42809" ("referenced relation " ++ quoted pname ++ " is not a table"))
          | otherwise -> throwIO (undefinedTable ("table " ++ quoted pname ++ " does not exist"))
  let pcols = tblColumns parent
  refs <-
    if null (conRefColumns c)
      then do
        when (null (tblPrimaryKey parent)) $ throwIO (sqlError "42704" ("there is no primary key for referenced table " ++ quoted pname))
        pure (tblPrimaryKey parent)
      else do
        rs <- forM (conRefColumns c) $ \n -> case lookup n (zip (map colName pcols) [0 ..]) of
          Just i -> pure i
          Nothing -> throwIO (undefinedColumn ("column " ++ quoted n ++ " referenced in foreign key constraint does not exist"))
        forM_ (zip [0 :: Int ..] (conRefColumns c)) $ \(i, n) ->
          when (n `elem` take i (conRefColumns c)) $ throwIO (sqlError "42701" ("column " ++ quoted n ++ " appears twice in foreign key constraint"))
        pure rs
  when (length refs /= length local) $ throwIO (sqlError "42830" "number of referencing and referenced columns for foreign key disagree")
  when (isNothing (parentKey parent refs)) $
    throwIO (sqlError "42830" ("there is no unique constraint matching given keys for referenced table " ++ quoted pname))
  fkn <- case conName c of
    Just n -> do
      when (n `elem` taken) $ throwIO (sqlError "42710" ("constraint " ++ quoted n ++ " for relation " ++ quoted name ++ " already exists"))
      pure n
    Nothing -> pure (derivedName name (map (colName . (cols !!)) local) (taken ++ schemaTaken))
  forM_ (zip local refs) $ \(l, r) -> do
    let lt = colType (cols !! l)
        rt = colType (pcols !! r)
    unless (comparablePair lt rt) $
      throwIO
        ( typeMismatch
            ( "foreign key constraint " ++ quoted fkn ++ " cannot be implemented: key columns "
                ++ quoted (colName (cols !! l)) ++ " and " ++ quoted (colName (pcols !! r))
                ++ " are of incompatible types: " ++ typeName lt ++ " and " ++ typeName rt
            )
        )
  -- a foreign key stays within its table kind (temp-tables.md §8)
  when (tblTemp parent && not (tblTemp t)) $ throwIO (sqlError "42P16" "constraints on permanent tables may reference only permanent tables")
  when (tblTemp t && not (tblTemp parent)) $ throwIO (sqlError "42P16" "constraints on temporary tables may reference only temporary tables")
  -- an action may not write a generated referencing column (generated-columns.md §2)
  when (any (\l -> isJust (colGenerated (cols !! l))) local) $ do
    when (actionCode (conOnUpdate c) >= 2) $ throwIO (syntaxError "invalid ON UPDATE action for foreign key constraint containing generated column")
    when (actionCode (conOnDelete c) >= 3) $ throwIO (syntaxError "invalid ON DELETE action for foreign key constraint containing generated column")
  pure
    ForeignKey
      { fkName = fkn
      , fkLocal = local
      , fkParent = pname
      , fkReferenced = refs
      , fkOnDelete = actionCode (conOnDelete c)
      , fkOnUpdate = actionCode (conOnUpdate c)
      , fkMatchFull = conMatchFull c
      }

-- | PostgreSQL's derived name: <table>_<cols…>_fkey cut to 63 bytes, suffix-walked (§6.2 step 7).
derivedName :: Name -> [Name] -> [Name] -> Name
derivedName table cols taken =
  head [n | i <- [0 :: Int ..], let label = "fkey" ++ (if i == 0 then "" else show i), let n = fit label table joined, n `notElem` taken]
  where
    joined = foldr1 (\a b -> a ++ "_" ++ b) cols
    blen = B.length . encode
    fit label l r
      | blen l + blen r > 63 - blen label - 2 =
          if blen l > blen r then fit label (init l) r else fit label l (init r)
      | otherwise = l ++ "_" ++ r ++ "_" ++ label

-- | §6.2 step 5: the admitted (local, referenced) type pairs.
comparablePair :: SqlType -> SqlType -> Bool
comparablePair l r =
  strip l == strip r
    || (isInteger l && isInteger r)
    || (isInteger l && tKind r == KDecimal)
    || (isFloat l && isFloat r)
  where
    strip t
      | isJust (tElement t) || not (null (tFields t)) = t
      | otherwise = t {tPrecision = -1, tScale = -1, tMaxLength = -1}

-- | The parent key the referenced columns name: the primary key (Nothing), or the first unique,
-- non-partial, plain-column B-tree index in name order whose column set matches.
parentKey :: Table -> [Int] -> Maybe (Maybe Index)
parentKey p refs
  | not (null (tblPrimaryKey p)) && sort (tblPrimaryKey p) == sorted = Just Nothing
  | otherwise = case [ix | ix <- tblIndexes p, usableUnique ix, sort (map ikColumn (ixKeys ix)) == sorted] of
      (ix : _) -> Just (Just ix)
      [] -> Nothing
  where
    sorted = sort refs
    usableUnique ix = ixUnique ix && ixKind ix == 0 && isNothing (ixPredicate ix) && all (isNothing . ikExpr) (ixKeys ix)

-- | A value's exact equal in another admitted key type (§6.2 step 5), or Nothing when it has none.
fkEqual :: Value -> SqlType -> Maybe Value
fkEqual v ty = case vDatum v of
  DNull -> Nothing
  DInt i
    | isInteger ty -> if inRange (toInteger i) then Just (Value ty (DInt i)) else Nothing
    | tKind ty == KDecimal -> Just (Value ty (DDec (decFromInteger (toInteger i))))
  DDec d
    | isInteger ty -> case decToIntegerExact d of
        Right n | inRange n -> Just (Value ty (DInt (fromInteger n)))
        _ -> Nothing
  DFloat f
    | tKind ty == KF32 ->
        let n = realToFrac (realToFrac f :: Float) :: Double
         in if n == f || isNaN f then Just (Value ty (DFloat n)) else Nothing
    | tKind ty == KF64 -> Just (Value ty (DFloat f))
  -- a class-rule use holds only its class's values (host-types.md §8): another one matches nothing
  DInt i | Just c <- hostUseClass ty -> if classIn c (toInteger i) then Just (Value ty (DInt i)) else Nothing
  DBytes b | Just (HcBytes w) <- hostUseClass ty, B.length b /= w -> Nothing
  _ -> Just v {vType = ty}
  where
    classIn c n = case c of
      HcInt16 -> n >= -32768 && n <= 32767
      HcInt32 -> n >= -2147483648 && n <= 2147483647
      _ -> True
    inRange n = case tKind ty of
      KI16 -> n >= -32768 && n <= 32767
      KI32 -> n >= -2147483648 && n <= 2147483647
      _ -> n >= -9223372036854775808 && n <= 9223372036854775807

-- | A child row's FK tuple, in FK slot order.
childTuple :: ForeignKey -> [Value] -> [Value]
childTuple fk row = map (row !!) (fkLocal fk)

tupleComplete :: [Value] -> Bool
tupleComplete = not . any isNull

-- | MATCH FULL rejects a tuple that mixes NULL and non-NULL members (§6.3).
matchFullViolated :: ForeignKey -> [Value] -> Bool
matchFullViolated fk tuple = fkMatchFull fk && any isNull tuple && not (all isNull tuple)

-- | The tuple (FK slot order) taken into the parent's column types, or Nothing when some member has
-- no equal there (it then matches no key).
parentValues :: Table -> ForeignKey -> [Value] -> Maybe [Value]
parentValues p fk tuple = mapM (\(v, r) -> fkEqual v (colType (tblColumns p !! r))) (zip tuple (fkReferenced fk))

-- | A complete tuple's identity in the parent's key space (the membership key of a keyed target).
tupleKey :: Table -> ForeignKey -> [Value] -> Maybe B.ByteString
tupleKey p fk tuple = do
  vs <- parentValues p fk tuple
  B.concat <$> mapM (either (const Nothing) Just . encodeKey) vs

-- | Whether the parent holds the complete tuple (the unmetered child-side probe, §6.4).
parentHas :: Table -> ForeignKey -> [Value] -> Bool
parentHas p fk tuple = case (parentValues p fk tuple, parentKey p (fkReferenced fk)) of
  (Just vs, Just key) ->
    let byCol = zip (fkReferenced fk) vs
     in case key of
          Nothing -> case mapM (\o -> lookup o byCol >>= either (const Nothing) Just . encodeKey) (tblPrimaryKey p) of
            Just parts -> isJust (treeGet (tblRows p) (B.concat parts))
            Nothing -> False
          Just ix -> case mapM (\k -> lookup (ikColumn k) byCol >>= \v -> either (const Nothing) Just (encodeOrderedSlot v (ikDesc k) (ikNullsFirst k))) (ixKeys ix) of
            Just parts -> not (null (prefixRange (ixTree ix) (B.concat parts)))
            Nothing -> False
  _ -> False

prefixBounds :: B.ByteString -> (Maybe (B.ByteString, Bool), Maybe (B.ByteString, Bool))
prefixBounds p = (Just (p, True), fmap (\s -> (s, False)) (successor p))
  where
    successor x = case B.findIndexEnd (/= 255) x of
      Nothing -> Nothing
      Just i -> Just (B.snoc (B.take i x) (B.index x i + 1))

prefixRange :: Tree -> B.ByteString -> [Entry]
prefixRange tr p = let (lo, hi) = prefixBounds p in treeRange tr lo hi

-- | Every (child table, FK) referencing @parent@, by child name then FK name (§6.5).
referencers :: Snapshot -> Name -> [(Table, ForeignKey)]
referencers snap parent =
  [(t, fk) | t <- sortOn (encode . tblName) (M.elems (snTables snap)), fk <- sortOn (encode . fkName) (tblForeignKeys t), fkParent fk == parent]

-- | A child key that can serve the reverse probe (§6.5 step 1–2): the child PK, then ordered,
-- non-partial, plain-column B-tree indexes in name order, whose leading k columns are the FK's
-- local set and whose trailing key columns are fixed-width scalars.
data ReversePath = ViaPk | ViaIndex Index

reversePath :: Table -> ForeignKey -> Maybe ReversePath
reversePath child fk
  | let pk = tblPrimaryKey child, length pk >= k, sort (take k pk) == local = Just ViaPk
  | otherwise = case filter usable (tblIndexes child) of
      (ix : _) -> Just (ViaIndex ix)
      [] -> Nothing
  where
    local = sort (fkLocal fk)
    k = length local
    usable ix =
      ixKind ix == 0
        && isNothing (ixPredicate ix)
        && length (ixKeys ix) >= k
        && all (isNothing . ikExpr) (take k (ixKeys ix))
        && sort (map ikColumn (take k (ixKeys ix))) == local
        && all (\key -> isNothing (ikExpr key) && fixedWidth (ikType key) > 0) (drop k (ixKeys ix))

-- | The reverse-probe prefix: the tuple taken into the child column types and encoded in the
-- chosen key's column order. Nothing when some value has no equal in the child type.
reversePrefix :: Table -> ForeignKey -> ReversePath -> [Value] -> Maybe B.ByteString
reversePrefix child fk path tuple = do
  vs <- mapM (\(v, l) -> fkEqual v (colType (tblColumns child !! l))) (zip tuple (fkLocal fk))
  let byCol = zip (fkLocal fk) vs
      k = length (fkLocal fk)
  case path of
    ViaPk -> B.concat <$> mapM (\o -> lookup o byCol >>= either (const Nothing) Just . encodeKey) (take k (tblPrimaryKey child))
    ViaIndex ix -> B.concat <$> mapM (\key -> lookup (ikColumn key) byCol >>= \v -> either (const Nothing) Just (encodeOrderedSlot v (ikDesc key) (ikNullsFirst key))) (take k (ixKeys ix))

chargePages :: Meter -> Int -> IO ()
chargePages m n = chargeN m (fromIntegral n * costPageRead) >> guard m

-- | Whether some child row still references the complete parent tuple (§6.5), metered (§6.11).
childReferences :: Meter -> Table -> Table -> ForeignKey -> [Value] -> IO Bool
childReferences m child parent fk tuple = case reversePath child fk of
  Just path -> case reversePrefix child fk path tuple of
    Nothing -> pure False
    Just p -> do
      let tr = case path of
            ViaPk -> tblRows child
            ViaIndex ix -> ixTree ix
          (lo, hi) = prefixBounds p
      chargePages m (rangePageCount tr lo hi)
      pure (not (null (treeRange tr lo hi)))
  Nothing -> do
    chargePages m (scanPageCount (tblRows child))
    let target = tupleKey parent fk tuple
        go [] = pure False
        go (e : es) = do
          chargeN m costStorageRowRead
          guard m
          vs <- either throwIO pure (rowValues (eRow e))
          let ct = childTuple fk vs
          if tupleComplete ct && isJust target && tupleKey parent fk ct == target then pure True else go es
    go (treeEntries (tblRows child))

-- | A keyed target's candidate child entries (§6.6): one prefix probe per distinct tuple through the
-- reverse path, de-duplicated and in storage-key order, or else every child row. The page block is
-- charged here; the caller charges a row read per entry and applies the membership test.
keyedGather :: Meter -> Table -> ForeignKey -> [[Value]] -> IO [Entry]
keyedGather m child fk tuples = case reversePath child fk of
  Nothing -> do
    chargePages m (scanPageCount (tblRows child))
    pure (treeEntries (tblRows child))
  Just path -> do
    let tbl = tblRows child
        probes = [p | t <- tuples, Just p <- [reversePrefix child fk path t]]
        parts = case path of
          ViaPk -> [(rangePageCount tbl lo hi, 0, treeRange tbl lo hi) | p <- probes, let (lo, hi) = prefixBounds p]
          ViaIndex ix ->
            [ (rangePageCount (ixTree ix) lo hi + sum (map fst fetched), length fetched, [e | (_, Just e) <- fetched])
            | p <- probes
            , let (lo, hi) = prefixBounds p
            , let keys = [indexEntryStorageKey ix (eKey e) | e <- treeRange (ixTree ix) lo hi]
            , let fetched = [(pointPageCount tbl key, treeGet tbl key) | key <- keys]
            ]
    -- the gather's block: its page reads, and one index_fetch per child row a child index hit
    -- point-fetches (cost.md §3 "index_fetch")
    chargeN m (fromIntegral (sum [n | (n, _, _) <- parts]) * costPageRead + fromIntegral (sum [f | (_, f, _) <- parts]) * costIndexFetch)
    guard m
    let uniq = M.elems (M.fromList [(eKey e, e) | (_, _, es) <- parts, e <- es])
    pure uniq

fkInsertViolation :: Name -> Name -> SqlError
fkInsertViolation t n = sqlError "23503" ("insert or update on table " ++ quoted t ++ " violates foreign key constraint " ++ quoted n)

fkDeleteViolation :: Name -> Name -> Name -> SqlError
fkDeleteViolation p n c = sqlError "23503" ("update or delete on table " ++ quoted p ++ " violates foreign key constraint " ++ quoted n ++ " on table " ++ quoted c)

_unusedFk :: (S.Set Int, [Int])
_unusedFk = (S.empty, nub [])

-- | The (child table, FK name) pairs whose parent probe walks the named unique index of @parent@.
fksOnIndex :: Snapshot -> Table -> Name -> [(Name, Name)]
fksOnIndex snap parent ix =
  [(tblName c, fkName fk) | (c, fk) <- referencers snap (tblName parent), Just (Just i) <- [parentKey parent (fkReferenced fk)], ixName i == ix]

-- | The pairs whose parent probe walks @parent@'s primary key.
fksOnPrimaryKey :: Snapshot -> Table -> [(Name, Name)]
fksOnPrimaryKey snap parent =
  [(tblName c, fkName fk) | (c, fk) <- referencers snap (tblName parent), Just Nothing <- [parentKey parent (fkReferenced fk)]]

dropForeignKeys :: [(Name, Name)] -> Snapshot -> Snapshot
dropForeignKeys pairs snap = snap {snTables = M.map (\t -> t {tblForeignKeys = [fk | fk <- tblForeignKeys t, (tblName t, fkName fk) `notElem` pairs]}) (snTables snap)}
