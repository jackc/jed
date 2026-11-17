-- | Statement execution: DDL, DML and transaction control over the single-writer snapshot model
-- (spec/design/transactions.md). A statement runs against the working snapshot and is
-- all-or-nothing: a failure leaves the snapshot as it was.
module Jed.Exec
  ( executeStatement
  , ExecResult (..)
  , TxState (..)
  , newTxState
  ) where

import Control.Exception (catch, throwIO)
import Control.Monad (foldM, forM, forM_, unless, when)
import qualified Data.ByteString as B
import Data.IORef
import qualified Data.IntSet as IS
import Data.Int (Int64)
import Data.List (find, nub, sortBy, sortOn)
import qualified Data.Map.Strict as M
import Data.Maybe (fromMaybe, isJust, isNothing, mapMaybe)
import Jed.Ast
import Jed.AstUtil
import Jed.Casts
import Jed.Catalog
import Jed.Compare
import Jed.Encoding
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.Meter
import Jed.Query
import Jed.Resolve
import Jed.Storage.Cell
import Jed.Storage.Leaf
import Jed.Storage.Tree
import Jed.Types
import Jed.Utf8 (encode)
import Jed.Value

data ExecResult = ExecResult {erNames :: [String], erTypes :: [SqlType], erRows :: [[Value]]}

-- | Session transaction state: Nothing = autocommit.
data TxState = TxState
  { txWorking :: IORef (Maybe Snapshot) -- ^ explicit block's working snapshot
  , txReadOnly :: IORef Bool
  , txFailed :: IORef Bool
  , txSavepoints :: IORef [(Name, Snapshot)]
  }

newTxState :: IO TxState
newTxState = TxState <$> newIORef Nothing <*> newIORef False <*> newIORef False <*> newIORef []

pageSizeDefault :: Int
pageSizeDefault = 8192

-- | Execute one statement against the committed snapshot reference and the session transaction.
executeStatement :: IORef Snapshot -> TxState -> (QCtx -> Hooks) -> Meter -> Statement -> [Value] -> IO ExecResult
executeStatement committed tx hooksFor meter stmt args = case stmt of
  STransaction action name ro -> transaction committed tx action name ro
  _ -> do
    working <- readIORef (txWorking tx)
    failed <- readIORef (txFailed tx)
    when (isJust working && failed) $ throwIO (sqlError "25P02" "current transaction is aborted, commands ignored until end of transaction block")
    base <- maybe (readIORef committed) pure working
    readOnly <- readIORef (txReadOnly tx)
    when (isJust working && readOnly && writes stmt) $ throwIO (sqlError "25006" "cannot execute statement in a read-only transaction")
    inits <- newIORef []
    let ctx = QCtx base args meter M.empty Nothing hooksFor inits
    res <- (Right <$> run ctx base) `catch` \(e :: SqlError) -> pure (Left e)
    case res of
      Left e -> do
        when (isJust working) $ writeIORef (txFailed tx) True
        throwIO e
      Right (out, snap') -> do
        case working of
          Just _ -> writeIORef (txWorking tx) (Just snap')
          Nothing -> writeIORef committed snap'
        pure out
  where
    run ctx base = case stmt of
      _ | isQueryStatement stmt -> do
        p <- planStatement ctx stmt
        runInits ctx meter
        rows <- collectPlan p meter
        pure (ExecResult (plNames p) (plTypes p) rows, base)
      SCreateTable {} -> (,) noRows <$> createTable ctx base stmt
      SDropTable names ifExists cascade -> (,) noRows <$> dropTables base names ifExists cascade
      SInsert {} -> insert ctx base stmt
      SUpdate {} -> update ctx base stmt
      SDelete {} -> delete ctx base stmt
      _ -> throwIO (featureNotSupported "statement is not implemented yet")
    noRows = ExecResult [] [] []

writes :: Statement -> Bool
writes = \case
  SInsert {} -> True
  SUpdate {} -> True
  SDelete {} -> True
  SMerge {} -> True
  SCreateTable {} -> True
  SDropTable {} -> True
  SAlterTable {} -> True
  SCreateIndex {} -> True
  SDropIndex {} -> True
  SCreateSequence {} -> True
  SDropSequence {} -> True
  SAlterSequence {} -> True
  SCreateView {} -> True
  SDropView {} -> True
  SCreateType {} -> True
  SDropType {} -> True
  SAnalyze {} -> True
  SWith _ _ b -> writes b
  _ -> False

transaction :: IORef Snapshot -> TxState -> String -> Maybe Name -> Bool -> IO ExecResult
transaction committed tx action name ro = do
  working <- readIORef (txWorking tx)
  case action of
    "begin" -> do
      when (isJust working) $ throwIO (sqlError "25001" "there is already a transaction in progress")
      s <- readIORef committed
      writeIORef (txWorking tx) (Just s)
      writeIORef (txReadOnly tx) ro
      writeIORef (txFailed tx) False
      writeIORef (txSavepoints tx) []
      pure noRows
    "commit" -> do
      failed <- readIORef (txFailed tx)
      case working of
        Just s | not failed -> writeIORef committed s
        _ -> pure ()
      reset
    "rollback" -> reset
    "savepoint" -> case working of
      Nothing -> throwIO (sqlError "25P01" "SAVEPOINT can only be used in transaction blocks")
      Just s -> do
        failed <- readIORef (txFailed tx)
        when failed $ throwIO (sqlError "25P02" "current transaction is aborted, commands ignored until end of transaction block")
        modifyIORef' (txSavepoints tx) (++ [(fromMaybe "" name, s)])
        pure noRows
    "release" -> case working of
      Nothing -> throwIO (sqlError "25P01" "RELEASE SAVEPOINT can only be used in transaction blocks")
      Just _ -> do
        sps <- readIORef (txSavepoints tx)
        case lastIndex (fromMaybe "" name) sps of
          Nothing -> throwIO (sqlError "3B001" ("savepoint \"" ++ fromMaybe "" name ++ "\" does not exist"))
          Just i -> writeIORef (txSavepoints tx) (take i sps) >> pure noRows
    "rollback_to" -> case working of
      Nothing -> throwIO (sqlError "25P01" "ROLLBACK TO SAVEPOINT can only be used in transaction blocks")
      Just _ -> do
        sps <- readIORef (txSavepoints tx)
        case lastIndex (fromMaybe "" name) sps of
          Nothing -> throwIO (sqlError "3B001" ("savepoint \"" ++ fromMaybe "" name ++ "\" does not exist"))
          Just i -> do
            writeIORef (txSavepoints tx) (take (i + 1) sps)
            writeIORef (txWorking tx) (Just (snd (sps !! i)))
            writeIORef (txFailed tx) False
            pure noRows
    _ -> throwIO (featureNotSupported "transaction command")
  where
    noRows = ExecResult [] [] []
    reset = do
      writeIORef (txWorking tx) Nothing
      writeIORef (txReadOnly tx) False
      writeIORef (txFailed tx) False
      writeIORef (txSavepoints tx) []
      pure noRows
    lastIndex n sps = case [i | (i, (m, _)) <- zip [0 ..] sps, m == n] of
      [] -> Nothing
      is -> Just (last is)

-- DDL --------------------------------------------------------------------------------------------

storable :: SqlType -> IO ()
storable t = when (tKind t `elem` [KUnknown, KRecord]) $ throwIO (featureNotSupported ("type " ++ typeName t ++ " is not storable"))

createTable :: QCtx -> Snapshot -> Statement -> IO Snapshot
createTable ctx snap st = do
  let name = last (ctName st)
  if relationTaken snap name
    then if ctIfNotExists st then pure snap else throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
    else do
      when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("relation name \"" ++ name ++ "\" is reserved"))
      when (isJust (ctOnCommit st) && not (ctTemp st)) $ throwIO (sqlError "42P16" "ON COMMIT can only be used on temporary tables")
      when (isJust (ctQuery st)) $ throwIO (featureNotSupported "CREATE TABLE AS is not implemented yet")
      frame <- newFrame
      r <- newResolver (qcArgs ctx) [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
      let defs = ctColumns st
      forM_ (zip [0 :: Int ..] defs) $ \(i, d) -> when (cdName d `elem` map cdName (take i defs)) $ throwIO (sqlError "42701" ("column \"" ++ cdName d ++ "\" specified more than once"))
      cols <- forM defs $ \d -> do
        t <- resolveType r (cdType d)
        storable t
        let cons = cdConstraints d
            notNull = any ((== "not_null") . conKind) cons || any ((== "primary_key") . conKind) cons
            defaults = [e | c <- cons, conKind c == "default", Just e <- [conExpr c]]
        when (length defaults > 1) $ throwIO (syntaxError ("multiple default values specified for column \"" ++ cdName d ++ "\""))
        dflt <- case defaults of
          [e] -> Just <$> columnDefault r e t
          _ -> pure Nothing
        pure (Column (cdName d) t notNull dflt 0 "C" Nothing)
      let tableCons = ctConstraints st ++ concat [[c {conColumns = [cdName d]} | c <- cdConstraints d, conKind c `elem` ["primary_key", "unique", "check"]] | d <- defs]
          pks = [c | c <- tableCons, conKind c == "primary_key"]
      when (length pks > 1) $ throwIO (sqlError "42P16" ("multiple primary keys for table \"" ++ name ++ "\" are not allowed"))
      pk <- case pks of
        [c] -> mapM (columnOrdinal cols) (conColumns c)
        _ -> pure []
      when (length (nub pk) /= length pk) $ throwIO (sqlError "42701" "column appears twice in primary key constraint")
      let cols' = [if i `elem` pk then c {colNotNull = True} else c | (i, c) <- zip [0 ..] cols]
          types = map colType cols'
      forM_ pk $ \o -> unless (keyable (types !! o)) $ throwIO (featureNotSupported ("primary key of type " ++ typeName (types !! o) ++ " is not supported"))
      let tbl0 = Table name cols' pk [] (emptyTree pageSizeDefault (tableCodec types pk)) 0 [] [] []
      -- UNIQUE constraints become unique indexes (constraints.md §5)
      tbl1 <-
        foldM
          ( \t c ->
              if conKind c /= "unique"
                then pure t
                else do
                  ords <- mapM (columnOrdinal cols') (conColumns c)
                  if ords == pk || ords `elem` map ixOrdinals (tblIndexes t)
                    then pure t
                    else do
                      let ixName' = fromMaybe (autoName (putTable t snap) name (map (colName . (cols' !!)) ords) "key") (conName c)
                      when (relationTaken (putTable t snap) ixName') $ throwIO (sqlError "42P07" ("relation \"" ++ ixName' ++ "\" already exists"))
                      let keys = [IndexKey o Nothing (types !! o) False False "C" | o <- ords]
                          ix = Index ixName' keys True True Nothing 0 (emptyTree pageSizeDefault indexCodec)
                      pure t {tblIndexes = sortOn (encode . ixName) (tblIndexes t ++ [ix]), tblUnique = tblUnique t ++ [ords]}
          )
          tbl0
          tableCons
      -- CHECK constraints
      checks <- fmap concat . forM [c | c <- tableCons, conKind c == "check"] $ \c -> case conExpr c of
        Just (Stored txt e) -> do
          cframe <- newFrame
          cr <- newResolver [] (tableBindings tbl1 Nothing) cframe Nothing (queryHooks ctx) (Just (qcMeter ctx))
          ce <- resolve cr e (Just tBool)
          when (exType ce /= tBool) $ throwIO (typeMismatch "argument of CHECK must be type boolean")
          touchedCols <- touched cr
          let ref = case IS.toList touchedCols of
                [i] -> Just (colName (cols' !! i))
                _ -> Nothing
          pure [(conName c, ref, txt, e)]
        _ -> pure []
      checkList <-
        foldM
          ( \acc (mname, ref, txt, e) -> do
              n <- case mname of
                Just n -> do
                  when (any ((== n) . chkName) acc) $ throwIO (sqlError "42710" ("constraint \"" ++ n ++ "\" for relation \"" ++ name ++ "\" already exists"))
                  pure n
                Nothing -> pure (head [cand | s <- [0 :: Int ..], let cand = objectName name ref ("check" ++ (if s == 0 then "" else show s)), not (any ((== cand) . chkName) acc), not (checkTaken snap cand)])
              pure (acc ++ [Check n txt e])
          )
          []
          checks
      pure (putTable tbl1 {tblChecks = sortOn (encode . chkName) checkList} snap)
  where
    ixOrdinals ix = map ikColumn (ixKeys ix)
    checkTaken s n = any (any ((== n) . chkName) . tblChecks) (M.elems (snTables s))

keyable :: SqlType -> Bool
keyable t = not (isFloat t) || True

columnOrdinal :: [Column] -> Name -> IO Int
columnOrdinal cols n = case lookup n (zip (map colName cols) [0 ..]) of
  Just i -> pure i
  Nothing -> throwIO (undefinedColumn ("column \"" ++ n ++ "\" named in key does not exist"))

-- | PostgreSQL's ChooseRelationName: "<table>_<cols>_<suffix>" with the smallest free number.
autoName :: Snapshot -> Name -> [Name] -> String -> Name
autoName snap table cols suffix =
  let base = table ++ "_" ++ foldr1 (\a b -> a ++ "_" ++ b) cols
   in head [n | i <- [0 :: Int ..], let n = base ++ "_" ++ suffix ++ (if i == 0 then "" else show i), not (relationTaken snap n)]

objectName :: Name -> Maybe Name -> String -> Name
objectName table col suffix = table ++ maybe "" ("_" ++) col ++ "_" ++ suffix

-- | A column default: a literal is pre-evaluated and coerced; any other expression is kept.
columnDefault :: Resolver -> Expr -> SqlType -> IO DefaultValue
columnDefault r syntax t = do
  validateDefault syntax
  case literalOf syntax of
    Just lit@(Lit k txt) -> do
      when (k == LString && (isInteger t || tKind t == KDecimal || tKind t == KBool)) $ throwIO (typeMismatch ("column is of type " ++ typeName t ++ " but default expression is of type text"))
      e <- resolveAssignment r lit t
      m <- maybe (throwIO (sqlError "XX000" "no meter")) pure (rMeter r)
      if k == LString && tKind t == KDate && txt `elem` ["now", "today", "tomorrow", "yesterday"]
        then pure (DefExpr (exprText syntax) (unwrap syntax))
        else DefConst <$> exRun e m
    _ -> do
      _ <- resolveAssignment r syntax t
      pure (DefExpr (exprText syntax) (unwrap syntax))
  where
    exprText (Stored s _) = s
    exprText _ = ""

validateDefault :: Expr -> IO ()
validateDefault e0 = go (unwrap e0)
  where
    go e = do
      case e of
        ColName _ -> throwIO (featureNotSupported "cannot use column reference in DEFAULT expression")
        Param i -> throwIO (sqlError "42P02" ("there is no parameter $" ++ show i))
        Subquery _ -> throwIO (featureNotSupported "cannot use subquery in DEFAULT expression")
        Exists _ -> throwIO (featureNotSupported "cannot use subquery in DEFAULT expression")
        In _ _ (Just _) _ -> throwIO (featureNotSupported "cannot use subquery in DEFAULT expression")
        WindowCall {} -> throwIO (sqlError "42P20" "window functions are not allowed in DEFAULT expressions")
        Call f | fName f `elem` ["count", "sum", "avg", "min", "max"] -> throwIO (sqlError "42803" "aggregate functions are not allowed in DEFAULT expressions")
        _ -> pure ()
      mapM_ go (children e)

dropTables :: Snapshot -> [QName] -> Bool -> Bool -> IO Snapshot
dropTables snap names ifExists _ = do
  let ns = nub (map last names)
  forM_ ns $ \n -> case lookupTable snap n of
    Just _ -> pure ()
    Nothing
      | M.member n (snViews snap) || M.member n (snSequences snap) || any (any ((== n) . ixName) . tblIndexes) (M.elems (snTables snap)) ->
          throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a table"))
      | ifExists -> pure ()
      | otherwise -> throwIO (undefinedTable ("table \"" ++ n ++ "\" does not exist"))
  pure (foldl (flip dropTable) snap ns)

-- DML --------------------------------------------------------------------------------------------

tableOf :: Snapshot -> QName -> IO Table
tableOf snap qn = case lookupTable snap (last qn) of
  Just t -> pure t
  Nothing -> throwIO (undefinedTable ("relation \"" ++ last qn ++ "\" does not exist"))

defaultExpr :: Resolver -> Column -> IO Expression
defaultExpr r c = case colDefault c of
  Nothing -> pure (constExpr (nullOf (colType c)))
  Just (DefConst v) -> do
    v' <- castValue Nothing v (colType c)
    pure (constExpr v')
  Just (DefExpr _ e) -> resolveAssignment r e (colType c)

insert :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
insert ctx snap st = do
  t <- tableOf snap (insTable st)
  when (insDefaults st && (not (null (insColumns st)) || isJust (insOverriding st))) $ throwIO (syntaxError "DEFAULT VALUES cannot have a column list")
  targets <- if null (insColumns st) then pure [0 .. length (tblColumns t) - 1] else forM (insColumns st) $ \n -> case tableColumnIndex t n of
    Just i -> pure i
    Nothing -> throwIO (undefinedColumn ("column \"" ++ n ++ "\" of relation \"" ++ tblName t ++ "\" does not exist"))
  when (length (nub targets) /= length targets) $ throwIO (sqlError "42701" "column specified more than once")
  frame <- newFrame
  r <- newResolver (qcArgs ctx) [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  let m = qcMeter ctx
      cols = tblColumns t
  candidates <- case insQuery st of
    Nothing -> do
      let rows = if insDefaults st then [[]] else insRows st
      exprRows <- forM rows $ \row -> do
        unless (insDefaults st) $ when (length row /= length targets) $ throwIO (syntaxError (if length row > length targets then "INSERT has more expressions than target columns" else "INSERT has more target columns than expressions"))
        let assigned = M.fromList (zip targets row)
        forM (zip [0 ..] cols) $ \(i, c) -> case M.lookup i assigned of
          Just Default -> defaultExpr r c
          Just e -> resolveAssignment r e (colType c)
          Nothing -> defaultExpr r c
      runInits ctx m
      forM exprRows $ \es -> do
        guard m
        mapM (\e -> exRun e m) es
    Just q -> do
      p <- planStatement ctx q
      when (length (plTypes p) /= length targets) $ throwIO (syntaxError "INSERT has more target columns than expressions")
      sframe <- newFrame
      let bs = [binding [] ("column" ++ show i) ty | (i, ty) <- zip [0 :: Int ..] (plTypes p)]
      sr <- newResolver (qcArgs ctx) bs sframe Nothing (queryHooks ctx) (Just m)
      projection <- forM (zip [0 ..] cols) $ \(i, c) -> case lookup i (zip targets [0 :: Int ..]) of
        Just srcIdx -> resolveAssignment sr (ColName ["column" ++ show srcIdx]) (colType c)
        Nothing -> defaultExpr r c
      runInits ctx m
      rows <- collectPlan p m
      forM rows $ \row -> do
        setFrame sframe row
        mapM (\e -> exRun e m) projection
  (t', n) <- foldM (\(tb, k) vals -> do tb' <- insertRow ctx tb vals; pure (tb', k + 1 :: Int)) (t, 0) candidates
  let _ = n
  pure (ExecResult [] [] [], putTable t' snap)

-- | Validate and store one row: NOT NULL, CHECK, primary-key and unique-index uniqueness.
insertRow :: QCtx -> Table -> [Value] -> IO Table
insertRow ctx t vals = do
  let m = qcMeter ctx
  guard m
  validateRow ctx t vals
  key <- either throwIO pure (storageKey t vals (tblNextRowId t))
  when (isJust (treeGet (tblRows t) key)) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ tblName t ++ "_pkey\""))
  ixs <- forM (tblIndexes t) $ \ix -> indexInsert ix vals key
  row <- planRow (Just m) pageSizeDefault key vals Nothing Nothing (tblPrimaryKey t)
  tree' <- either throwIO pure (treePut (tblRows t) (Entry key row))
  pure t {tblRows = tree', tblIndexes = ixs, tblNextRowId = if null (tblPrimaryKey t) then tblNextRowId t + 1 else tblNextRowId t}

validateRow :: QCtx -> Table -> [Value] -> IO ()
validateRow ctx t vals = do
  forM_ (zip (tblColumns t) vals) $ \(c, v) ->
    when (colNotNull c && isNull v) $ throwIO (sqlError "23502" ("null value in column \"" ++ colName c ++ "\" of relation \"" ++ tblName t ++ "\" violates not-null constraint"))
  unless (null (tblChecks t)) $ do
    frame <- newFrame
    r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
    setFrame frame vals
    forM_ (tblChecks t) $ \c -> do
      e <- resolve r (chkExpr c) (Just tBool)
      v <- exRun e (qcMeter ctx)
      when (not (isNull v) && not (boolOf v)) $ throwIO (sqlError "23514" ("new row for relation \"" ++ tblName t ++ "\" violates check constraint \"" ++ chkName c ++ "\""))

-- | An index entry key: one ordered slot per element, then the storage key.
indexEntryKey :: Index -> [Value] -> B.ByteString -> IO B.ByteString
indexEntryKey ix vals storage = do
  slots <- forM (ixKeys ix) $ \k -> either throwIO pure (encodeOrderedSlot (vals !! ikColumn k) (ikDesc k) (ikNullsFirst k))
  pure (B.concat slots `B.append` storage)

indexInsert :: Index -> [Value] -> B.ByteString -> IO Index
indexInsert ix vals storage = do
  key <- indexEntryKey ix vals storage
  when (ixUnique ix && not (any (isNull . (vals !!) . ikColumn) (ixKeys ix))) $ do
    prefix <- B.concat <$> forM (ixKeys ix) (\k -> either throwIO pure (encodeOrderedSlot (vals !! ikColumn k) (ikDesc k) (ikNullsFirst k)))
    let clash = any (\e -> prefix `B.isPrefixOf` eKey e && B.drop (B.length prefix) (eKey e) /= storage) (treeEntries (ixTree ix))
    when clash $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ ixName ix ++ "\""))
  tree' <- either throwIO pure (treePut (ixTree ix) (Entry key (Row [])))
  pure ix {ixTree = tree'}

indexRemove :: Index -> [Value] -> B.ByteString -> IO Index
indexRemove ix vals storage = do
  key <- indexEntryKey ix vals storage
  tree' <- either throwIO pure (treeRemove (ixTree ix) key)
  pure ix {ixTree = tree'}

-- | The rows a DELETE/UPDATE target scan visits: full scan with page block + per-row reads + WHERE.
targetScan :: QCtx -> Table -> Maybe Name -> Maybe Expr -> IO ([(B.ByteString, [Value], Row)], Frame, Resolver)
targetScan ctx t alias wh = do
  frame <- newFrame
  r <- newResolver (qcArgs ctx) (tableBindings t alias) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  pred' <- forM wh $ \w -> do
    old <- readIORef (rFold r)
    writeIORef (rFold r) True
    e <- filterPredicate r w
    writeIORef (rFold r) old
    when (exType e /= tBool) $ throwIO (typeMismatch "argument of WHERE must be type boolean")
    pure e
  let m = qcMeter ctx
      contradiction = case pred' of
        Just e | Just v <- exFolded e -> isNull v || not (boolOf v)
        _ -> False
  runInits ctx m
  if contradiction
    then pure ([], frame, r)
    else do
      chargeN m (fromIntegral (scanPageCount (tblRows t)) * costPageRead)
      hits <- fmap concat . forM (treeEntries (tblRows t)) $ \e -> do
        chargeN m costStorageRowRead
        vals <- tableRowValues t e
        setFrame frame vals
        ok <- case pred' of
          Nothing -> pure True
          Just p -> do
            v <- exRun p m
            pure (not (isNull v) && boolOf v)
        pure [(eKey e, vals, eRow e) | ok]
      pure (hits, frame, r)

delete :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
delete ctx snap st = do
  t <- tableOf snap (delTable st)
  (hits, _, _) <- targetScan ctx t (delAlias st) (delWhere st)
  t' <-
    foldM
      ( \tb (key, vals, _) -> do
          tree' <- either throwIO pure (treeRemove (tblRows tb) key)
          ixs <- forM (tblIndexes tb) $ \ix -> indexRemove ix vals key
          pure tb {tblRows = tree', tblIndexes = ixs}
      )
      t
      hits
  pure (ExecResult [] [] [], putTable t' snap)

update :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
update ctx snap st = do
  t <- tableOf snap (updTable st)
  let cols = tblColumns t
  targets <- forM (updAssignments st) $ \(n, e) -> case tableColumnIndex t n of
    Just i -> pure (i, e)
    Nothing -> throwIO (undefinedColumn ("column \"" ++ n ++ "\" of relation \"" ++ tblName t ++ "\" does not exist"))
  when (length (nub (map fst targets)) /= length targets) $ throwIO (sqlError "42601" "multiple assignments to same column")
  (hits, frame, r) <- targetScan ctx t (updAlias st) (updWhere st)
  assigns <- forM targets $ \(i, e) -> case e of
    Default -> (,) i <$> defaultExpr r (cols !! i)
    ColName ["default"] -> (,) i <$> defaultExpr r (cols !! i)
    _ -> (,) i <$> resolveAssignment r e (colType (cols !! i))
  let m = qcMeter ctx
  -- phase one: compute every new row; phase two: validate and write (all-or-nothing)
  newRows <- forM hits $ \(key, vals, row) -> do
    setFrame frame vals
    news <- forM assigns $ \(i, e) -> (,) i <$> exRun e m
    let vals' = [maybe v id (lookup i news) | (i, v) <- zip [0 ..] vals]
    pure (key, vals, vals', row)
  t' <-
    foldM
      ( \tb (key, vals, vals', row) -> do
          guard m
          validateRow ctx tb vals'
          newKey <- either throwIO pure (storageKey tb vals' 0)
          let newKey' = if null (tblPrimaryKey tb) then key else newKey
          tree1 <- either throwIO pure (treeRemove (tblRows tb) key)
          ixs1 <- forM (tblIndexes tb) $ \ix -> indexRemove ix vals key
          when (newKey' /= key && isJust (treeGet tree1 newKey')) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ tblName tb ++ "_pkey\""))
          ixs2 <- forM ixs1 $ \ix -> indexInsert ix vals' newKey'
          let changed = [not (valuesEqual a b) || isJust (lookup i assignsIdx) | (i, (a, b)) <- zip [0 :: Int ..] (zip vals vals')]
              assignsIdx = [(i, ()) | (i, _) <- assigns]
          row' <- planRow (Just m) pageSizeDefault newKey' vals' (Just row) (Just changed) (tblPrimaryKey tb)
          tree2 <- either throwIO pure (treePut tree1 (Entry newKey' row'))
          pure tb {tblRows = tree2, tblIndexes = ixs2}
      )
      t
      newRows
  pure (ExecResult [] [] [], putTable t' snap)

_unused :: (Int64, Maybe Int)
_unused = (0, find (const True) [])
