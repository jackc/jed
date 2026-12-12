-- | Opening an on-disk image into an in-memory database (the harness `# fixture:` path,
-- conformance.md §1): the image is parsed and validated by 'Jed.FileImage'; its catalog is
-- re-created through the ordinary DDL path (so every derived structure is the engine's own), and
-- each table's stored records are placed into its tree as stored. Values stay undecoded until read,
-- so a corrupt value or overflow chain is XX001 only when touched.
module Jed.ImageLoad
  ( openImage
  ) where

import Control.Exception (catch, evaluate, throw, throwIO, try)
import Control.Monad (foldM, forM, forM_, unless, when)
import qualified Data.ByteString as B
import Data.Bits ((.&.))
import Data.List (intercalate, sortOn)
import qualified Data.Map.Strict as M
import Data.Maybe (fromMaybe, isJust)
import qualified Data.Set as S
import Jed.Catalog
import Jed.Encoding (corrupt, decodeValue, fixedWidth, runReader)
import Jed.Engine
import Jed.Env
import Jed.Error
import Jed.Host (hostTypeNamed)
import Jed.FileImage
import Jed.Storage.Cell (Cell (..), Row (..))
import Jed.Storage.Leaf (Entry (..), decodeLeaf, indexCodec, leafKeys, tableCodec)
import Jed.Storage.Tree (Tree (..), emptyTree, treeEntries, treePut)
import Jed.Types
import Jed.Ast (Expr (Unparsed), Statement (SUnparsed))
import Jed.Parser (parseExpression, parseStatement)
import Jed.Value

-- | Open the image bytes as a fresh in-memory database over `env`.
openImage :: Environment -> B.ByteString -> IO Database
openImage env bytes = do
  im <- either throwIO pure (readImage bytes)
  db <- newMemoryDatabase env
  h <- newSession db
  let es = imEntries im
      tables = [t | ETable t <- es]
      types = [(n, fs) | EType n fs <- es]
      seqs = [s | ESeq s <- es]
      views = [v | EView v <- es]
      run sql = (() <$ runSql h sql []) `catch` \(e :: SqlError) ->
        throwIO (corrupt ("catalog definition rejected: " ++ errMessage e ++ " (" ++ sql ++ ")"))
  -- composite types, dependencies first; a dangling or cyclic reference is XX001
  let typeNames = S.fromList (map fst types)
      refsOf fs = [n | (_, td, _) <- fs, n <- compositeRefs td]
  forM_ types $ \(_, fs) -> forM_ (refsOf fs) $ \n -> unless (S.member n typeNames) $ throwIO (corrupt ("composite type " ++ n ++ " does not exist"))
  ordered <- either throwIO pure (topo [(n, refsOf fs) | (n, fs) <- types])
  forM_ ordered $ \n -> case lookup n types of
    Just fs -> run ("CREATE TYPE " ++ qi n ++ " AS (" ++ intercalate ", " [qi f ++ " " ++ typeSql td ++ (if nn then " NOT NULL" else "") | (f, td, nn) <- fs] ++ ")")
    Nothing -> pure ()
  forM_ tables $ \t -> forM_ (ctbColumns t) $ \c -> forM_ (compositeRefs (ccType c)) $ \n ->
    unless (S.member n typeNames) $ throwIO (corrupt ("composite type " ++ n ++ " does not exist"))
  -- sequences an identity column does not create itself
  let identityOwned s = case csOwner s of
        Just (tn, o) -> any (\t -> ctbName t == tn && o < length (ctbColumns t) && ccFlags (ctbColumns t !! o) .&. 0x10 /= 0) tables
        Nothing -> False
  forM_ [s | s <- seqs, not (identityOwned s)] $ \s -> run ("CREATE SEQUENCE " ++ qi (csName s))
  -- Never interpret a stored lane through an unrelated registration.
  let checkClass td = case td of
        THost n cls component version _ -> case hostTypeNamed (envHost env) n >>= hostInfo of
          Just h | hiComponent h == component && hiVersion h == version &&
                   lookup cls [(1, HcBool), (2, HcInt16), (3, HcInt32), (4, HcInt64)] == Just (hiClass h) -> pure ()
          _ -> throwIO (sqlError "XX002" ("unavailable host codec " ++ n))
        TArray e -> checkClass e
        _ -> pure ()
  forM_ tables $ \t -> mapM_ (checkClass . ccType) (ctbColumns t)
  forM_ types $ \(_, fs) -> mapM_ (\(_, td, _) -> checkClass td) fs
  -- tables (keys, columns, checks); indexes and foreign keys follow the rows
  forM_ tables $ \t -> run (createTableSql t)
  -- the rows, as stored
  forM_ tables $ \t -> loadRows db im t
  -- indexes, unique and exclusion constraints, then foreign keys
  forM_ tables $ \t -> do
    let excluded = S.fromList (map exIndex (ctbExcls t))
    forM_ [ix | ix <- ctbIndexes t, not (S.member (ciName ix) excluded), indexParses ix] $ \ix -> run (indexSql t ix)
    forM_ (ctbExcls t) $ \ex -> do
      let backing = [ix | ix <- ctbIndexes t, ciName ix == exIndex ex]
      when (all indexParses backing) $ run (exclusionSql t ex backing)
    -- an index whose key expression or predicate does not parse is kept as stored: never seeked,
    -- never maintained (its tree is empty), and every use of it is XX003
    forM_ [ix | ix <- ctbIndexes t, not (indexParses ix)] $ \ix -> addUnparsedIndex db t ix [ex | ex <- ctbExcls t, exIndex ex == ciName ix]
  forM_ tables $ \t -> forM_ (ctbFks t) $ \fk -> run (fkSql t fk tables)
  -- views, dependencies first
  -- views are parsed but not planned at open (views.md §3); one whose text does not parse is kept
  -- unparsed. Their dependency lists are checked from the stored bytes.
  _ <- either throwIO pure (topo [(cvwName v, [d | (1, d, _) <- cvwDeps v]) | v <- views])
  snapV <- readCommitted db
  forM_ views $ \v -> forM_ (cvwDeps v) $ \(k, d, cs) -> do
    let ok = case k of
          0 -> maybe False (\tb -> all (`elem` map colName (tblColumns tb)) cs) (lookupTable snapV d)
          1 -> any ((== d) . cvwName) views
          2 -> M.member d (snSequences snapV)
          _ -> M.member d (snTypes snapV)
    unless ok $ throwIO (corrupt ("view " ++ cvwName v ++ " depends on a missing " ++ d))
    when (k == 1 && d == cvwName v) $ throwIO (corrupt "a view depends on itself")
  let viewRecord v =
        View (cvwName v) [ViewColumn c dflt | (c, dflt) <- cvwColumns v] (cvwDef v)
          (either (const (SUnparsed ("view \"" ++ cvwName v ++ "\""))) id (parseStatement (cvwDef v)))
          [(k, d) | (k, d, _) <- cvwDeps v] (cvwCheckOption v) (cvwFlags v .&. 3) (cvwFlags v .&. 4 /= 0) (cvwFlags v .&. 8 /= 0)
  writeCommitted db snapV {snViews = foldl (\m v -> M.insert (cvwName v) (viewRecord v) m) (snViews snapV) views}
  -- the persisted sequence state and constant defaults
  snap0 <- readIORef' db
  snap1 <- foldM (patchTable im) snap0 tables
  let snap2 = foldl patchSeq snap1 seqs
      -- a referenced collation pinned to another Unicode version than the loaded one leaves every
      -- table keyed by it version-skewed: read-only, its collated keys never seeked (collation.md §12)
      skewedColls = [ccoName c | ECollation c <- es, ccoName c `elem` map fst (envCollations env), ccoUnicode c /= loadedUnicodeVersion]
      skewedTables = [ctbName t | t <- tables, any (\c -> maybe False (`elem` skewedColls) (ccCollation c)) (ctbColumns t)]
  writeCommitted db snap2 {snSkewed = skewedTables}
  -- the image's trees keep its page size: their nodes split at its capacity, so a fixture's tables
  -- grow and are costed as the file's would (format.md "Page model"). Trees created later use this
  -- core's default page size (FINDINGS 43).
  when (imPageSize im /= 8192) $ do
    snap3 <- readCommitted db
    let resize tr = foldM treePut (emptyTree (imPageSize im) (tCodec tr)) (treeEntries tr)
        resizeTable tb = do
          rows <- resize (tblRows tb)
          ixs <- mapM (\ix -> (\x -> ix {ixTree = x}) <$> resize (ixTree ix)) (tblIndexes tb)
          pure tb {tblRows = rows, tblIndexes = ixs}
    tbs <- either throwIO pure (mapM (\tb -> if tblTemp tb then Right tb else resizeTable tb) (snTables snap3))
    writeCommitted db snap3 {snTables = tbs}
  pure db
  where
    patchSeq snap s = case M.lookup (csName s) (snSequences snap) of
      Just q -> snap {snSequences = M.insert (csName s) q {seqIncrement = csIncrement s, seqMin = csMin s, seqMax = csMax s, seqStart = csStart s, seqCache = csCache s, seqLast = csLast s, seqCycle = csFlags s .&. 1 /= 0, seqCalled = csFlags s .&. 2 /= 0} (snSequences snap)}
      Nothing -> snap
    patchTable image snap t = case lookupTable snap (ctbName t) of
      Nothing -> pure snap
      Just tb -> do
        cols <- forM (zip (tblColumns tb) (ctbColumns t)) $ \(col, cc) -> case (ccDefaultValue cc, ccDefaultExpr cc) of
          (Just bs, _) -> do
            v <- either throwIO pure (runReader (decodeValue (colType col)) bs)
            pure col {colDefault = Just (DefConst v)}
          (_, Just e) | ccFlags cc .&. 0x90 == 0, not (parses e) ->
            pure col {colDefault = Just (DefExpr e (Unparsed ("default of column \"" ++ ccName cc ++ "\" of table \"" ++ ctbName t ++ "\"")))}
          _ -> pure col
        let unparsedChecks' = [Check (chName c) (chText c) (Unparsed ("check constraint \"" ++ chName c ++ "\" of table \"" ++ ctbName t ++ "\"")) | c <- ctbChecks t, not (parses (chText c))]
            checks = sortOn chkName (tblChecks tb ++ unparsedChecks')
            roots = [(ciName ix, ciRoot ix) | ix <- ctbIndexes t, ciKind ix == 2, ciRoot ix /= 0]
            attach ix = case lookup (ixName ix) roots of
              Just root -> ix {ixGistImage = Just (root, checkGistPages image root)}
              Nothing -> ix
        pure (putTable tb {tblColumns = cols, tblChecks = checks, tblIndexes = map attach (tblIndexes tb)} snap)

-- | The Unicode version of the bundled collations (spec/collation/17.0.0).
loadedUnicodeVersion :: String
loadedUnicodeVersion = "17.0.0"

parses :: String -> Bool
parses txt = either (const False) (const True) (parseExpression txt)

indexParses :: CatIndex -> Bool
indexParses ix = all parses ([e | Left e <- ciKeys ix] ++ maybe [] pure (ciPredicate ix))

-- | An index kept with its stored text (unparsable-definitions.md §3.4): its tree stays empty.
addUnparsedIndex :: Database -> CatTable -> CatIndex -> [CatExcl] -> IO ()
addUnparsedIndex db t ix excls = do
  snap <- readCommitted db
  tb <- maybe (throwIO (corrupt ("table " ++ ctbName t ++ " missing"))) pure (lookupTable snap (ctbName t))
  let detail = "index \"" ++ ciName ix ++ "\" of table \"" ++ ctbName t ++ "\""
      expr txt = either (const (Unparsed detail)) id (parseExpression txt)
      key (k, o) = case k of
        Right c -> let col = tblColumns tb !! c in IndexKey c Nothing (colType col) (o .&. 1 /= 0) (o .&. 2 /= 0) (colCollation col)
        Left txt -> IndexKey (-1) (Just (txt, expr txt)) tText (o .&. 1 /= 0) (o .&. 2 /= 0) "C"
      ops = case excls of
        (ex : _) -> [if op == 0 then "&&" else "=" | (_, op) <- exElems ex]
        [] -> []
      index = Index (ciName ix) (map key (zip (ciKeys ix) (ciKeyOptions ix ++ repeat 0))) (ciFlags ix .&. 1 /= 0) (ciFlags ix .&. 0x20 /= 0 || not (null excls))
        (fmap (\p -> (p, expr p)) (ciPredicate ix)) (ciKind ix) (emptyTree 8192 indexCodec) ops Nothing Nothing []
  writeCommitted db (putTable tb {tblIndexes = sortOn ixName (tblIndexes tb ++ [index])} snap)

readIORef' :: Database -> IO Snapshot
readIORef' db = readCommitted db

compositeRefs :: TypeDesc -> [String]
compositeRefs td = case td of
  TComposite n -> [n]
  TArray e -> compositeRefs e
  _ -> []

-- | Dependency order (each name after what it references); a cycle is XX001.
topo :: [(String, [String])] -> Result [String]
topo nodes = go [] S.empty (map fst nodes)
  where
    deps = M.fromList nodes
    go acc _ [] = Right (reverse acc)
    go acc done (n : rest)
      | S.member n done = go acc done rest
      | otherwise = do
          (acc', done') <- visit acc done S.empty n
          go acc' done' rest
    visit acc done path n
      | S.member n done = Right (acc, done)
      | S.member n path = Left (corrupt "cyclic catalog reference")
      | otherwise = do
          (acc', done') <- foldM (\(a, d) m -> if M.member m deps then visit a d (S.insert n path) m else Right (a, d)) (acc, done) (M.findWithDefault [] n deps)
          Right (n : acc', S.insert n done')

qi :: String -> String
qi n = "\"" ++ concatMap (\c -> if c == '"' then "\"\"" else [c]) n ++ "\""

typeSql :: TypeDesc -> String
typeSql td = case td of
  TComposite n -> qi n
  THost n _ _ _ _ -> qi n
  TEnum n -> qi n
  TDomain n -> qi n
  TArray e -> typeSql e ++ "[]"
  TRange c -> fromMaybe "int4range" (lookup c [(2, "int4range"), (3, "int8range"), (6, "numrange"), (9, "tsrange"), (10, "tstzrange"), (16, "daterange")])
  TScalar code p s v tp _ -> case code of
    1 -> "i16"
    2 -> "i32"
    3 -> "i64"
    4 -> if v > 0 then "varchar(" ++ show v ++ ")" else "text"
    5 -> "boolean"
    6 -> if p > 0 then "decimal(" ++ show p ++ ", " ++ show s ++ ")" else "decimal"
    7 -> "bytea"
    8 -> "uuid"
    9 -> "timestamp" ++ (if tp /= 0xFF && tp <= 6 then "(" ++ show tp ++ ")" else "")
    10 -> "timestamptz" ++ (if tp /= 0xFF && tp <= 6 then "(" ++ show tp ++ ")" else "")
    11 -> "interval"
    12 -> "f64"
    13 -> "f32"
    16 -> "date"
    18 -> "json"
    19 -> "jsonb"
    20 -> "jsonpath"
    24 -> "time" ++ (if tp /= 0xFF && tp <= 6 then "(" ++ show tp ++ ")" else "")
    _ -> "text"

createTableSql :: CatTable -> String
createTableSql t =
  let col c =
        qi (ccName c) ++ " " ++ typeSql (ccType c)
          ++ maybe "" (\n -> " COLLATE " ++ qi n) (ccCollation c)
          ++ (if ccFlags c .&. 2 /= 0 && ccFlags c .&. 0x10 == 0 then " NOT NULL" else "")
          ++ case (ccFlags c .&. 0x80 /= 0, ccFlags c .&. 0x10 /= 0, ccDefaultExpr c) of
            (True, _, Just e) -> " GENERATED ALWAYS AS (" ++ e ++ ")" ++ (if ccFlags c .&. 1 /= 0 then " VIRTUAL" else " STORED")
            (_, True, _) -> if ccFlags c .&. 0x20 /= 0 then " GENERATED ALWAYS AS IDENTITY" else " GENERATED BY DEFAULT AS IDENTITY"
            (_, _, Just e) | parses e -> " DEFAULT " ++ e
            _ -> ""
      pk = [" PRIMARY KEY (" ++ intercalate ", " [qi (ccName (ctbColumns t !! o)) | o <- ctbPk t] ++ ")" | not (null (ctbPk t))]
      checks = ["CONSTRAINT " ++ qi (chName c) ++ " CHECK (" ++ chText c ++ ")" | c <- ctbChecks t, parses (chText c)]
   in "CREATE TABLE " ++ qi (ctbName t) ++ " (" ++ intercalate ", " (map col (ctbColumns t) ++ map (drop 1) pk ++ checks) ++ ")"

keySql :: CatTable -> CatIndex -> [String]
keySql t ix =
  [ either (\e -> "(" ++ e ++ ")") (\o -> qi (ccName (ctbColumns t !! o))) k
      ++ (if o .&. 1 /= 0 then " DESC" else "")
      ++ (if o .&. 2 /= 0 then " NULLS FIRST" else if o .&. 1 /= 0 then " NULLS LAST" else "")
  | (k, o) <- zip (ciKeys ix) (ciKeyOptions ix ++ repeat 0)
  ]

indexSql :: CatTable -> CatIndex -> String
indexSql t ix
  | ciFlags ix .&. 0x20 /= 0 = "ALTER TABLE " ++ qi (ctbName t) ++ " ADD CONSTRAINT " ++ qi (ciName ix) ++ " UNIQUE (" ++ intercalate ", " (keySql t ix) ++ ")"
  | otherwise =
      "CREATE " ++ (if ciFlags ix .&. 1 /= 0 then "UNIQUE " else "") ++ "INDEX " ++ qi (ciName ix) ++ " ON " ++ qi (ctbName t)
        ++ (case ciKind ix of 1 -> " USING gin"; 2 -> " USING gist"; _ -> "")
        ++ " (" ++ intercalate ", " (keySql t ix) ++ ")"
        ++ maybe "" (" WHERE " ++) (ciPredicate ix)

exclusionSql :: CatTable -> CatExcl -> [CatIndex] -> String
exclusionSql t ex ixs =
  let method = case ixs of
        (ix : _) | ciKind ix == 0 -> "btree"
        _ -> "gist"
      pr = case ixs of
        (ix : _) -> maybe "" (\p -> " WHERE (" ++ p ++ ")") (ciPredicate ix)
        [] -> ""
   in "ALTER TABLE " ++ qi (ctbName t) ++ " ADD CONSTRAINT " ++ qi (exName ex) ++ " EXCLUDE USING " ++ method ++ " ("
        ++ intercalate ", " [qi (ccName (ctbColumns t !! o)) ++ " WITH " ++ (if op == 0 then "&&" else "=") | (o, op) <- exElems ex] ++ ")" ++ pr

fkSql :: CatTable -> CatFk -> [CatTable] -> String
fkSql t fk tables =
  let parentCols = case [p | p <- tables, ctbName p == fkcParent fk] of
        (p : _) -> [if o < length (ctbColumns p) then ccName (ctbColumns p !! o) else "?" | o <- fkcRef fk]
        [] -> map (const "?") (fkcRef fk)
      action c = fromMaybe "NO ACTION" (lookup c [(0, "NO ACTION"), (1, "RESTRICT"), (2, "CASCADE"), (3, "SET NULL"), (4, "SET DEFAULT")])
   in "ALTER TABLE " ++ qi (ctbName t) ++ " ADD CONSTRAINT " ++ qi (fkcName fk) ++ " FOREIGN KEY ("
        ++ intercalate ", " [qi (ccName (ctbColumns t !! o)) | o <- fkcLocal fk] ++ ") REFERENCES " ++ qi (fkcParent fk)
        ++ " (" ++ intercalate ", " (map qi parentCols) ++ ")"
        ++ (if fkcActions fk .&. 0x40 /= 0 then " MATCH FULL" else "")
        ++ " ON DELETE " ++ action (fkcActions fk .&. 7) ++ " ON UPDATE " ++ action ((fkcActions fk `div` 8) .&. 7)

-- | Place a table's stored records into its tree. Leaf structure is checked here; an external
-- value's chain is read only when the value is.
loadRows :: Database -> Image -> CatTable -> IO ()
loadRows db im t = when (ctbRoot t /= 0) $ do
  snap <- readCommitted db
  tb <- maybe (throwIO (corrupt ("table " ++ ctbName t ++ " missing"))) pure (lookupTable snap (ctbName t))
  let codec = tableCodec (map colType (tblColumns tb)) (tblPrimaryKey tb)
  leaves <- either throwIO pure (treeLeaves im (ctbRoot t))
  -- a leaf that does not decode under this table's layout faults on first touch: it stands in the
  -- tree as one record at its lower bound whose every value is that XX001
  let placeholder _ lower = Entry (fromMaybe B.empty lower) (Row [faultCell (colType c) | c <- tblColumns tb])
      faultCell ty =
        let w = fixedWidth ty
         in Cell ty Nothing 0 (B.singleton 0x78) (-1) 1 1 B.empty (if w > 0 then Just (B.replicate w 0) else Nothing)
  entries <- fmap concat . forM leaves $ \(_, payload, n, lower) -> do
    -- the leaf's structure (keys, directories, stored bytes) is checked now, its values later
    r <- try (either throwIO pure (decodeLeaf codec 0 payload n) >>= \es -> es <$ evaluate (sum [B.length (eKey e) + sum [cTag c + B.length (cStored c) | c <- rowCells (eRow e)] | e <- es]))
    -- every record of a leaf whose keys still read faults on touch; a leaf whose head does not read
    -- stands as one record at its lower bound
    pure $ case r of
      Right es -> es
      Left (err :: SqlError) -> case leafKeys codec payload n of
        Right (ks, _) -> [(placeholder err lower) {eKey = k} | k <- ks]
        Left _ -> [placeholder err lower]
  let fill e = e {eRow = Row (map fillCell (rowCells (eRow e)))}
      fillCell c
        | cFirstPage c /= 0 && B.null (cStored c) = c {cStored = either throw id (overflowBytes im (cFirstPage c) (cStoredLen c)), cFirstPage = cFirstPage c}
        | otherwise = c
  tree <- either throwIO pure (foldM treePut (tblRows tb) (map fill entries))
  let rowid = if null (tblPrimaryKey tb) then maximum (0 : [beInt (eKey e) | e <- entries]) + 1 else tblNextRowId tb
  writeCommitted db (putTable tb {tblRows = tree, tblNextRowId = rowid} snap)
  noteCountSkew db (ctbName t) (ctbRowCount t - toInteger (length entries))
  where
    beInt k = foldl (\a b -> a * 256 + toInteger b) 0 (B.unpack k) - 2 ^ (63 :: Int)
    _ = (emptyTree, isJust)
