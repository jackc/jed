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
import Data.Bits ((.&.), (.|.))
import Data.List (find, isPrefixOf, nub, sortBy, sortOn)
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
    deps <- newIORef []
    let ctx = QCtx base args meter M.empty Nothing hooksFor inits deps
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
      SCreateIndex {} -> (,) noRows <$> createIndex ctx base stmt
      SCreateView {} -> (,) noRows <$> createView ctx base stmt
      SDropView names ifExists cascade -> (,) noRows <$> dropViews base (map last names) ifExists cascade
      SCreateType qn fields -> (,) noRows <$> createType ctx base (last qn) fields
      SDropType names ifExists cascade -> (,) noRows <$> dropTypes base (map last names) ifExists cascade
      SDropIndex names ifExists _ -> (,) noRows <$> dropIndexes base names ifExists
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

-- | PostgreSQL's ChooseRelationName: "<table>_<cols>_<suffix>" with the smallest free number,
-- truncating the longer of table/column parts so the name fits 63 bytes.
autoName :: Snapshot -> Name -> [Name] -> String -> Name
autoName snap table cols suffix = autoNameJoined snap table (foldr1 (\a b -> a ++ "_" ++ b) cols) suffix

autoNameJoined :: Snapshot -> Name -> String -> String -> Name
autoNameJoined snap table column kind =
  head [n | i <- [0 :: Int ..], let label = kind ++ (if i == 0 then "" else show i), let n = fit label table column, not (relationTaken snap n)]
  where
    blen = B.length . encode
    fit label l r
      | blen l + blen r > 63 - blen label - 2 =
          if blen l > blen r then fit label (init l) r else fit label l (init r)
      | otherwise = l ++ "_" ++ r ++ "_" ++ label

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
dropTables snap names ifExists cascade = do
  let ns = nub (map last names)
  forM_ ns $ \n -> case lookupTable snap n of
    Just _ -> pure ()
    Nothing
      | M.member n (snViews snap) || M.member n (snSequences snap) || any (any ((== n) . ixName) . tblIndexes) (M.elems (snTables snap)) ->
          throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a table"))
      | ifExists -> pure ()
      | otherwise -> throwIO (undefinedTable ("table \"" ++ n ++ "\" does not exist"))
  let dependents = [viewName v | v <- M.elems (snViews snap), any (\(k, d) -> k == 0 && d `elem` ns) (viewDeps v)]
  snap' <-
    if null dependents
      then pure snap
      else if cascade then dropViews snap dependents False True else throwIO (sqlError "2BP01" ("cannot drop table " ++ head ns ++ " because other objects depend on it"))
  pure (foldl (flip dropTable) snap' ns)

-- RETURNING ---------------------------------------------------------------------------------------

-- | A RETURNING projection, resolved before the mutation and evaluated over every changed row once
-- the statement has succeeded (Java Returning).
data Ret = Ret
  { rtNames :: [String]
  , rtExprs :: [Expression]
  , rtFrame :: Frame
  , rtBaseOld :: Bool
  , rtOldVis :: Bool
  , rtNewVis :: Bool
  , rtNulls :: [Value]
  , rtPending :: IORef [([Value], [Value])]
  , rtResolver :: Resolver
  }

newReturning :: QCtx -> Table -> Maybe Name -> Maybe Returning -> Bool -> IO (Maybe Ret)
newReturning _ _ _ Nothing _ = pure Nothing
newReturning ctx t alias (Just ret) baseOld = do
  let target = fromMaybe (tblName t) alias
      oldA = retOld ret
      newA = retNew ret
      oldRenamed = oldA /= "old"
      newRenamed = newA /= "new"
  when ((oldRenamed && oldA == target) || (newRenamed && newA == target) || (oldRenamed && newRenamed && oldA == newA)) $
    throwIO (sqlError "42712" "table name specified more than once")
  let oldVis = target /= oldA && not (newRenamed && newA == oldA)
      newVis = target /= newA && not (oldRenamed && oldA == newA)
      colBindings q = [(binding [q] (colName c) (colType c)) {bQualifiedOnly = True, bColl = if collatable (colType c) then collImplicit (Just (colCollation c)) else collNone} | c <- tblColumns t]
      bs = tableBindings t alias ++ (if oldVis then colBindings oldA else []) ++ (if newVis then colBindings newA else [])
  frame <- newFrame
  r <- newResolver (qcArgs ctx) bs frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  parts <- fmap concat . forM (retItems ret) $ \it -> case itemExpr it of
    Star q -> do
      let qual = if null q then target else last q
      unless (qual == target || (oldVis && qual == oldA) || (newVis && qual == newA)) $ throwIO (undefinedTable ("missing FROM-clause entry for table \"" ++ qual ++ "\""))
      forM (tblColumns t) $ \c -> (,) (colName c) <$> resolve r (ColName [qual, colName c]) Nothing
    e -> do
      x <- resolve r e Nothing
      pure [(fromMaybe (outputName e) (itemAlias it), x)]
  pending <- newIORef []
  pure (Just (Ret (map fst parts) (map snd parts) frame baseOld oldVis newVis (map (nullOf . colType) (tblColumns t)) pending r))

retAdd :: Maybe Ret -> Maybe [Value] -> Maybe [Value] -> IO ()
retAdd Nothing _ _ = pure ()
retAdd (Just rt) old new = modifyIORef' (rtPending rt) ((fromMaybe (rtNulls rt) old, fromMaybe (rtNulls rt) new) :)

retFinish :: Meter -> Maybe Ret -> IO ExecResult
retFinish _ Nothing = pure (ExecResult [] [] [])
retFinish m (Just rt) = do
  pending <- reverse <$> readIORef (rtPending rt)
  rows <- forM pending $ \(old, new) -> do
    setFrame (rtFrame rt) ((if rtBaseOld rt then old else new) ++ (if rtOldVis rt then old else []) ++ (if rtNewVis rt then new else []))
    charge m costRowProduced
    guard m
    mapM (\e -> exRun e m) (rtExprs rt)
  pure (ExecResult (rtNames rt) (map exType (rtExprs rt)) rows)

-- Views and composite types ------------------------------------------------------------------------

createView :: QCtx -> Snapshot -> Statement -> IO Snapshot
createView ctx snap st = do
  let name = last (cvName st)
  when (take 4 name == "jed_") $ throwIO (sqlError "42939" ("view name \"" ++ name ++ "\" is reserved"))
  let taken = relationTaken snap name
  if taken && cvIfNotExists st
    then pure snap
    else do
      when (writes (cvQuery st)) $ throwIO (featureNotSupported "views must not contain data-modifying statements in WITH")
      writeIORef (qcDeps ctx) []
      p <- planStatement ctx (cvQuery st)
      deps <- nub . reverse <$> readIORef (qcDeps ctx)
      flags <- parseViewOptions (cvOptions st)
      when (cvCheckOption st /= 0 && (flags .&. 12) /= 0) $ throwIO (sqlError "22023" "check option specified more than once")
      let checkOption
            | cvCheckOption st /= 0 = cvCheckOption st
            | flags .&. 4 /= 0 = 1
            | flags .&. 8 /= 0 = 2
            | otherwise = 0
          types = plTypes p
      when (length (cvColumns st) > length types) $ throwIO (syntaxError "CREATE VIEW specifies more column names than columns")
      let names = [if i < length (cvColumns st) then cvColumns st !! i else plNames p !! i | i <- [0 .. length types - 1]]
      forM_ (zip [0 :: Int ..] names) $ \(i, n) -> when (n `elem` take i names) $ throwIO (sqlError "42701" ("column \"" ++ n ++ "\" specified more than once"))
      forM_ types $ \t -> when (tKind t == KRecord || (tKind t == KArray && fmap tKind (tElement t) == Just KRecord)) $ throwIO (sqlError "42P16" "column has pseudo-type record")
      when (null names) $ throwIO (featureNotSupported "views must have at least one column")
      cols <-
        if taken
          then do
            unless (cvReplace st) $ throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
            prev <- maybe (throwIO (sqlError "42809" ("\"" ++ name ++ "\" is not a view"))) pure (M.lookup name (snViews snap))
            when (length names < length (viewColumns prev)) $ throwIO (sqlError "42P16" "cannot drop columns from view")
            forM_ (zip names (viewColumns prev)) $ \(n, vc) -> when (n /= vcName vc) $ throwIO (sqlError "42P16" ("cannot change name of view column \"" ++ vcName vc ++ "\" to \"" ++ n ++ "\""))
            pure (zipWith (\n i -> ViewColumn n (if i < length (viewColumns prev) then vcDefault (viewColumns prev !! i) else Nothing)) names [0 ..])
          else pure [ViewColumn n Nothing | n <- names]
      let v = View name cols (cvDefinition st) (cvQuery st) deps checkOption (flags .&. 3)
          snap' = snap {snViews = M.insert name v (snViews snap)}
      when (viewCycle snap' name name []) $ throwIO (sqlError "42P17" ("infinite recursion detected in rules for relation \"" ++ name ++ "\""))
      pure snap'

viewCycle :: Snapshot -> Name -> Name -> [Name] -> Bool
viewCycle snap start cur visited
  | cur `elem` visited = False
  | otherwise = case M.lookup cur (snViews snap) of
      Nothing -> False
      Just v -> or [d == start || viewCycle snap start d (cur : visited) | (1, d) <- viewDeps v]

parseViewOptions :: [(Name, String)] -> IO Int
parseViewOptions opts = foldM step 0 (zip [0 :: Int ..] opts)
  where
    step flags (i, (n, raw)) = do
      when (n `elem` map fst (take i opts)) $ throwIO (sqlError "22023" ("parameter \"" ++ n ++ "\" specified more than once"))
      let v = map toLowerC raw
      if n == "check_option"
        then case v of
          "local" -> pure (flags .|. 4)
          "cascaded" -> pure (flags .|. 8)
          _ -> throwIO (sqlError "22023" "invalid value for enum option \"check_option\"")
        else do
          bit <- case n of
            "security_barrier" -> pure 1
            "security_invoker" -> pure 2
            _ -> throwIO (sqlError "22023" ("unrecognized parameter \"" ++ n ++ "\""))
          let yes = v == "1" || v == "on" || (not (null v) && (v `isPrefixOf` "true" || v `isPrefixOf` "yes"))
              no = v == "0" || (not (null v) && (v `isPrefixOf` "false" || v `isPrefixOf` "no")) || (length v >= 2 && v `isPrefixOf` "off")
          unless (yes || no) $ throwIO (sqlError "22023" ("invalid value for boolean option \"" ++ n ++ "\""))
          pure (if yes then flags .|. bit else flags)
    toLowerC c = if c >= 'A' && c <= 'Z' then toEnum (fromEnum c + 32) else c

dropViews :: Snapshot -> [Name] -> Bool -> Bool -> IO Snapshot
dropViews snap names ifExists cascade = do
  drops0 <- fmap concat . forM names $ \n -> do
    when (M.member n (snTables snap)) $ throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not a view"))
    if M.member n (snViews snap)
      then pure [n]
      else if ifExists then pure [] else throwIO (undefinedTable ("view \"" ++ n ++ "\" does not exist"))
  let close ds =
        let more = [viewName v | v <- M.elems (snViews snap), viewName v `notElem` ds, any (\(k, d) -> k == 1 && d `elem` ds) (viewDeps v)]
         in if null more then pure ds else if cascade then close (ds ++ more) else throwIO (sqlError "2BP01" ("cannot drop view " ++ head ds ++ " because other objects depend on it"))
  drops <- close (nub drops0)
  pure snap {snViews = foldr M.delete (snViews snap) drops}

createType :: QCtx -> Snapshot -> Name -> [ColumnDef] -> IO Snapshot
createType ctx snap name defs = do
  let builtin = either (const False) (const True) (namedType name)
  when (M.member name (snTypes snap) || builtin) $ throwIO (sqlError "42710" ("type \"" ++ name ++ "\" already exists"))
  frame <- newFrame
  r <- newResolver [] [] frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  fields <-
    foldM
      ( \acc d -> do
          when (cdName d `elem` map fieldName acc) $ throwIO (sqlError "42701" ("attribute \"" ++ cdName d ++ "\" specified more than once"))
          notNull <- foldM (\nn c -> case conKind c of
                                "not_null" -> pure True
                                "null" -> pure nn
                                _ -> throwIO (featureNotSupported "composite type attributes cannot have constraints")) False (cdConstraints d)
          t <- resolveType r (cdType d)
          pure (acc ++ [TField (cdName d) t notNull])
      )
      []
      defs
  let t = tComposite name fields
  when (compositeDepth t > 32) $ throwIO (sqlError "54001" "composite type nesting exceeds 32 levels")
  pure snap {snTypes = M.insert name t (snTypes snap)}

compositeDepth :: SqlType -> Int
compositeDepth t = case tKind t of
  KArray -> maybe 0 compositeDepth (tElement t)
  KComposite -> 1 + maximum (0 : map (compositeDepth . fieldType) (tFields t))
  _ -> 0

typeDependsOn :: Name -> SqlType -> Bool
typeDependsOn n t = case tKind t of
  KArray -> maybe False (typeDependsOn n) (tElement t)
  KComposite -> tName t == Just n || any (typeDependsOn n . fieldType) (tFields t)
  _ -> False

dropTypes :: Snapshot -> [Name] -> Bool -> Bool -> IO Snapshot
dropTypes snap0 names ifExists cascade = foldM one snap0 names
  where
    one snap n
      | not (M.member n (snTypes snap)) = if ifExists then pure snap else throwIO (sqlError "42704" ("type \"" ++ n ++ "\" does not exist"))
      | otherwise = do
          let used = any (any (typeDependsOn n . colType) . tblColumns) (M.elems (snTables snap)) || any (\t -> tName t /= Just n && typeDependsOn n t) (M.elems (snTypes snap))
          when used $ throwIO (sqlError (if cascade then "0A000" else "2BP01") ("cannot drop type " ++ n ++ " because other objects depend on it"))
          let views = [viewName v | v <- M.elems (snViews snap), (3, n) `elem` viewDeps v]
          snap' <- if null views then pure snap else if cascade then dropViews snap views False True else throwIO (sqlError "2BP01" ("cannot drop type " ++ n ++ " because other objects depend on it"))
          pure snap' {snTypes = M.delete n (snTypes snap')}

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
  ret <- newReturning ctx t (insAlias st) (insReturning st) False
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
  fns <- indexKeyFns ctx t
  t' <- foldM (\tb vals -> do tb' <- insertRow ctx fns tb vals; retAdd ret Nothing (Just vals); pure tb') t candidates
  out <- retFinish m ret
  pure (out, putTable t' snap)

-- | Validate and store one row: NOT NULL, CHECK, primary-key and unique-index uniqueness.
insertRow :: QCtx -> [IxKeyFn] -> Table -> [Value] -> IO Table
insertRow ctx fns t vals = do
  let m = qcMeter ctx
  guard m
  validateRow ctx t vals
  key <- either throwIO pure (storageKey t vals (tblNextRowId t))
  when (isJust (treeGet (tblRows t) key)) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ tblName t ++ "_pkey\""))
  ixs <- forM (zip fns (tblIndexes t)) $ \(fn, ix) -> indexInsert fn ix vals key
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

-- | An index entry builder: the entry key (ordered slots, then the storage key) and, for a unique
-- index whose key holds no NULL, the slot prefix that must not repeat. Nothing for a row a
-- partial index's predicate excludes. Key evaluation is unmetered (Java Indexes.Evaluator).
type IxKeyFn = [Value] -> B.ByteString -> IO (Maybe (B.ByteString, Maybe B.ByteString))

indexKeyFn :: QCtx -> Table -> Index -> IO IxKeyFn
indexKeyFn ctx t ix
  | all (isNothing . ikExpr) (ixKeys ix) && isNothing (ixPredicate ix) =
      pure $ \vals storage -> build (map ((vals !!) . ikColumn) (ixKeys ix)) storage
  | otherwise = do
      frame <- newFrame
      r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just m)
      keys <- forM (ixKeys ix) $ \k -> resolve r (keySyntax k) (Just (ikType k))
      pred' <- forM (ixPredicate ix) (writtenPredicate r . snd)
      pure $ \vals storage -> unmetered m $ do
        setFrame frame vals
        ok <- case pred' of
          Nothing -> pure True
          Just p -> do
            v <- exRun p m
            pure (not (isNull v) && boolOf v)
        if not ok
          then pure Nothing
          else do
            vs <- mapM (\e -> exRun e m) keys
            build vs storage
  where
    m = qcMeter ctx
    keySyntax k = maybe (ColName [colName (tblColumns t !! ikColumn k)]) snd (ikExpr k)
    build vs storage = do
      slots <- forM (zip vs (ixKeys ix)) $ \(v, k) -> either throwIO pure (encodeOrderedSlot v (ikDesc k) (ikNullsFirst k))
      let prefix = B.concat slots
      pure (Just (prefix `B.append` storage, if ixUnique ix && not (any isNull vs) then Just prefix else Nothing))

indexKeyFns :: QCtx -> Table -> IO [IxKeyFn]
indexKeyFns ctx t = mapM (indexKeyFn ctx t) (tblIndexes t)

-- | The first byte string greater than every string with this prefix.
prefixAfter :: B.ByteString -> Maybe B.ByteString
prefixAfter p = case B.findIndexEnd (/= 255) p of
  Nothing -> Nothing
  Just i -> Just (B.snoc (B.take i p) (B.index p i + 1))

indexPut :: Index -> (B.ByteString, Maybe B.ByteString) -> IO Index
indexPut ix (key, unique) = do
  forM_ unique $ \prefix -> do
    let clash = treeRange (ixTree ix) (Just (prefix, True)) (fmap (\u -> (u, False)) (prefixAfter prefix))
    unless (null clash) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ ixName ix ++ "\""))
  tree' <- either throwIO pure (treePut (ixTree ix) (Entry key (Row [])))
  pure ix {ixTree = tree'}

indexInsert :: IxKeyFn -> Index -> [Value] -> B.ByteString -> IO Index
indexInsert fn ix vals storage = fn vals storage >>= maybe (pure ix) (indexPut ix)

indexRemove :: IxKeyFn -> Index -> [Value] -> B.ByteString -> IO Index
indexRemove fn ix vals storage =
  fn vals storage >>= \case
    Nothing -> pure ix
    Just (key, _) -> do
      tree' <- either throwIO pure (treeRemove (ixTree ix) key)
      pure ix {ixTree = tree'}

createIndex :: QCtx -> Snapshot -> Statement -> IO Snapshot
createIndex ctx snap st = do
  let tname = last (ciTable st)
  when (M.member tname (snViews snap)) $ throwIO (sqlError "42809" ("\"" ++ tname ++ "\" is not a table"))
  t <- tableOf snap (ciTable st)
  case ciMethod st of
    "btree" -> pure ()
    "gist" -> throwIO (featureNotSupported "index method gist is not implemented yet")
    "gin" -> throwIO (featureNotSupported "index method gin is not implemented yet")
    other -> throwIO (sqlError "42704" ("access method \"" ++ other ++ "\" does not exist"))
  let m = qcMeter ctx
  frame <- newFrame
  r <- newResolver [] (tableBindings t Nothing) frame Nothing (queryHooks ctx) (Just m)
  (keys, parts) <-
    foldM
      ( \(ks, ps) kd -> do
          let syntax = unwrap (ikdExpr kd)
          when (isJust (ikdOpclass kd)) $ throwIO (featureNotSupported "explicit index operator class is not supported")
          (col, e) <- case syntax of
            ColName [n] -> do
              e <- resolve r syntax Nothing
              pure (fromMaybe (-1) (tableColumnIndex t n), e)
            ColName _ -> throwIO (syntaxError "qualified index column")
            _ -> do
              validateIndexExpression syntax
              e <- resolve r syntax Nothing
              pure (-1, e)
          unless (indexable (exType e)) $ throwIO (featureNotSupported ("type " ++ typeName (exType e) ++ " is not indexable"))
          let storedExpr = case ikdExpr kd of
                Stored txt ex -> Just (txt, ex)
                ex -> Just ("", ex)
              key = IndexKey col (if col >= 0 then Nothing else storedExpr) (exType e) (ikdDesc kd) (fromMaybe (ikdDesc kd) (ikdNullsFirst kd)) "C"
              part = if col >= 0 then colName (tblColumns t !! col) else case syntax of
                Call f -> fName f
                _ -> "expr"
              cand = head [c | i <- [0 :: Int ..], let c = if i == 0 then part else part ++ show i, c `notElem` ps]
          pure (ks ++ [key], ps ++ [cand])
      )
      ([], [])
      (ciKeys st)
  predicate <- forM (ciWhere st) $ \w -> do
    validateIndexExpression (unwrap w)
    e <- resolve r w (Just tBool)
    when (exType e /= tBool) $ throwIO (typeMismatch "index predicate must be boolean")
    pure (case w of Stored txt ex -> (txt, ex); ex -> ("", ex))
  name <- case ciName st of
    Nothing -> pure (autoNameJoined snap tname (foldr1 (\a b -> a ++ "_" ++ b) parts) "idx")
    Just qn -> do
      when (take 4 (last qn) == "jed_") $ throwIO (sqlError "42939" ("index name \"" ++ last qn ++ "\" is reserved"))
      pure (last qn)
  if relationTaken snap name
    then if ciIfNotExists st then pure snap else throwIO (sqlError "42P07" ("relation \"" ++ name ++ "\" already exists"))
    else do
      let ix0 = Index name keys (ciUnique st) False predicate 0 (emptyTree pageSizeDefault indexCodec)
      fn <- indexKeyFn ctx t ix0
      chargeN m (fromIntegral (scanPageCount (tblRows t)) * costPageRead)
      guard m
      entries <- fmap concat . forM (treeEntries (tblRows t)) $ \e -> do
        chargeN m costStorageRowRead
        guard m
        vals <- tableRowValues t e
        maybe [] pure <$> fn vals (eKey e)
      ix <- foldM indexPut ix0 (sortOn fst entries)
      pure (putTable t {tblIndexes = sortOn (encode . ixName) (tblIndexes t ++ [ix])} snap)

-- | Index expressions and predicates admit no subqueries, aggregates or window functions.
validateIndexExpression :: Expr -> IO ()
validateIndexExpression e = do
  case e of
    Subquery _ -> throwIO (featureNotSupported "cannot use subquery in index expression")
    Exists _ -> throwIO (featureNotSupported "cannot use subquery in index expression")
    In _ _ (Just _) _ -> throwIO (featureNotSupported "cannot use subquery in index expression")
    WindowCall {} -> throwIO (sqlError "42P20" "window functions are not allowed in index expressions")
    Param _ -> throwIO (sqlError "42P02" "there is no parameter in index expression")
    Call f | fName f `elem` aggregateNames -> throwIO (sqlError "42803" "aggregate functions are not allowed in index expressions")
    _ -> pure ()
  mapM_ validateIndexExpression (children e)

indexable :: SqlType -> Bool
indexable t = case tKind t of
  KJson -> False
  KJsonpath -> False
  KUnknown -> False
  KRecord -> False
  KArray -> maybe True indexable (tElement t)
  KRange -> maybe True indexable (tElement t)
  KComposite -> all (indexable . fieldType) (tFields t)
  _ -> True

dropIndexes :: Snapshot -> [QName] -> Bool -> IO Snapshot
dropIndexes snap0 names ifExists = foldM one snap0 (map last names)
  where
    one snap n = case [t | t <- M.elems (snTables snap), any ((== n) . ixName) (tblIndexes t)] of
      [] | relationTaken snap n -> throwIO (sqlError "42809" ("\"" ++ n ++ "\" is not an index"))
         | ifExists -> pure snap
         | otherwise -> throwIO (sqlError "42704" ("index \"" ++ n ++ "\" does not exist"))
      (t : _) -> do
        when (any (\ix -> ixName ix == n && ixConstraint ix) (tblIndexes t)) $
          throwIO (sqlError "2BP01" ("cannot drop index " ++ n ++ " because constraint " ++ n ++ " on table " ++ tblName t ++ " requires it"))
        pure (putTable t {tblIndexes = filter ((/= n) . ixName) (tblIndexes t)} snap)

-- | A DELETE/UPDATE target: resolve the WHERE predicate over the table's columns, run initplans,
-- then stream the scan (page block first, one storage_row_read per row, then the filter) calling
-- the visitor for each accepted row (cost.md §3).
data Target = Target {tgFrame :: Frame, tgResolver :: Resolver, tgPred :: Maybe Expression, tgContradiction :: Bool}

targetPlan :: QCtx -> Table -> Maybe Name -> Maybe Expr -> IO Target
targetPlan ctx t alias wh = do
  frame <- newFrame
  r <- newResolver (qcArgs ctx) (tableBindings t alias) frame Nothing (queryHooks ctx) (Just (qcMeter ctx))
  pred' <- forM wh $ \w -> do
    old <- readIORef (rFold r)
    writeIORef (rFold r) True
    e <- filterPredicate r w
    writeIORef (rFold r) old
    when (exType e /= tBool) $ throwIO (typeMismatch "argument of WHERE must be type boolean")
    pure e
  let contradiction = case pred' of
        Just e | Just v <- exFolded e -> isNull v || not (boolOf v)
        _ -> False
  pure (Target frame r pred' contradiction)

targetScan :: QCtx -> Table -> Target -> (Entry -> [Value] -> IO ()) -> IO ()
targetScan ctx t tg visit = do
  let m = qcMeter ctx
  runInits ctx m
  unless (tgContradiction tg) $ do
    chargeN m (fromIntegral (scanPageCount (tblRows t)) * costPageRead)
    guard m
    forM_ (treeEntries (tblRows t)) $ \e -> do
      chargeN m costStorageRowRead
      guard m
      vals <- tableRowValues t e
      setFrame (tgFrame tg) vals
      ok <- case tgPred tg of
        Nothing -> pure True
        Just p -> do
          v <- exRun p m
          pure (not (isNull v) && boolOf v)
      when ok (visit e vals)

-- | One staged index edit: the old entry to remove, the new entry to add, and its unique prefix.
data IxChange = IxChange (Maybe B.ByteString) (Maybe B.ByteString) (Maybe B.ByteString)

stageIndexChanges :: [IxKeyFn] -> Maybe ([Value], B.ByteString) -> Maybe ([Value], B.ByteString) -> IO [Maybe IxChange]
stageIndexChanges fns old new = forM fns $ \fn -> do
  o <- maybe (pure Nothing) (\(vs, k) -> fn vs k) old
  n <- maybe (pure Nothing) (\(vs, k) -> fn vs k) new
  pure $ case (o, n) of
    (Nothing, Nothing) -> Nothing
    (Just (a, _), Just (b, _)) | a == b -> Nothing
    _ -> Just (IxChange (fmap fst o) (fmap fst n) (n >>= snd))

-- | Apply staged edits in the statement's canonical order (Java IndexMutation.apply): paired
-- non-unique updates edit in row order; otherwise every removal precedes every insertion, which
-- validates uniqueness as an end-state rule; a paired unique index keeps the paired physical order.
applyIndexChanges :: Bool -> Table -> [[IxChange]] -> IO Table
applyIndexChanges paired t perIndex = do
  ixs <- forM (zip (tblIndexes t) perIndex) $ \(ix, changes) -> do
    let tree0 = ixTree ix
        pairedTree = foldM (\tr (IxChange o n _) -> do
                                tr1 <- maybe (Right tr) (treeRemove tr) o
                                maybe (Right tr1) (\k -> treePut tr1 (Entry k (Row []))) n) tree0 changes
    if paired && not (ixUnique ix)
      then either throwIO (\tr -> pure ix {ixTree = tr}) pairedTree
      else do
        removed <- either throwIO pure (foldM (\tr (IxChange o _ _) -> maybe (Right tr) (treeRemove tr) o) tree0 changes)
        validated <- foldM (\ix' (IxChange _ n p) -> maybe (pure ix') (\k -> indexPut ix' (k, p)) n) ix {ixTree = removed} changes
        if paired then either throwIO (\tr -> pure ix {ixTree = tr}) pairedTree else pure validated
  pure t {tblIndexes = ixs}

delete :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
delete ctx snap st = do
  t <- tableOf snap (delTable st)
  unless (null (delUsing st)) $ throwIO (featureNotSupported "DELETE USING is not implemented yet")
  tg <- targetPlan ctx t (delAlias st) (delWhere st)
  ret <- newReturning ctx t (delAlias st) (delReturning st) True
  fns <- indexKeyFns ctx t
  treeRef <- newIORef (tblRows t)
  changesRef <- newIORef []
  targetScan ctx t tg $ \e vals -> do
    cs <- stageIndexChanges fns (Just (vals, eKey e)) Nothing
    modifyIORef' changesRef (cs :)
    tr <- readIORef treeRef
    tr' <- either throwIO pure (treeRemove tr (eKey e))
    writeIORef treeRef tr'
    retAdd ret (Just vals) Nothing
  changes <- reverse <$> readIORef changesRef
  out <- retFinish (qcMeter ctx) ret
  if null changes
    then pure (out, snap)
    else do
      tree <- readIORef treeRef
      t' <- applyIndexChanges False t {tblRows = tree} (perIndex (length (tblIndexes t)) changes)
      pure (out, putTable t' snap)

perIndex :: Int -> [[Maybe IxChange]] -> [[IxChange]]
perIndex n rows = [[c | row <- rows, Just c <- [row !! i]] | i <- [0 .. n - 1]]

update :: QCtx -> Snapshot -> Statement -> IO (ExecResult, Snapshot)
update ctx snap st = do
  t <- tableOf snap (updTable st)
  unless (null (updFrom st)) $ throwIO (featureNotSupported "UPDATE FROM is not implemented yet")
  let cols = tblColumns t
      m = qcMeter ctx
  tg <- targetPlan ctx t (updAlias st) (updWhere st)
  let r = tgResolver tg
  targets <- forM (updAssignments st) $ \(n, e) -> case tableColumnIndex t n of
    Just i -> pure (i, e)
    Nothing -> throwIO (undefinedColumn ("column \"" ++ n ++ "\" of relation \"" ++ tblName t ++ "\" does not exist"))
  forM_ (zip [0 :: Int ..] targets) $ \(k, (i, _)) -> when (i `elem` map fst (take k targets)) $ throwIO (sqlError "42701" ("multiple assignments to same column \"" ++ colName (cols !! i) ++ "\""))
  assigns <- forM targets $ \(i, e) -> do
    let c = cols !! i
        isDefault = case e of
          Default -> True
          _ -> False
    when (colIdentity c == 2 && not isDefault) $ throwIO (sqlError "428C9" ("column \"" ++ colName c ++ "\" can only be updated to DEFAULT"))
    (,) i <$> (if isDefault then defaultExpr r c else resolveAssignment r e (colType c))
  ret <- newReturning ctx t (updAlias st) (updReturning st) False
  fns <- indexKeyFns ctx t
  let changed = [i `elem` map fst assigns | i <- [0 .. length cols - 1]]
      pkAssigned = any (`elem` tblPrimaryKey t) (map fst assigns)
  treeRef <- newIORef (tblRows t)
  physRef <- newIORef (tblRows t)
  replRef <- newIORef (M.empty :: M.Map B.ByteString Entry)
  orderRef <- newIORef []
  changesRef <- newIORef []
  targetScan ctx t tg $ \e vals -> do
    news <- forM assigns $ \(i, ex) -> (,) i <$> exRun ex m
    let vals' = [maybe v id (lookup i news) | (i, v) <- zip [0 ..] vals]
    key <- if null (tblPrimaryKey t) then pure (eKey e) else either throwIO pure (storageKey t vals' 0)
    validateRow ctx t vals'
    repl <- readIORef replRef
    when (M.member key repl) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ tblName t ++ "_pkey\""))
    cs <- stageIndexChanges fns (Just (vals, eKey e)) (Just (vals', key))
    modifyIORef' changesRef (cs :)
    modifyIORef' treeRef (\tr -> either (const tr) id (treeRemove tr (eKey e)))
    when pkAssigned $ modifyIORef' physRef (\tr -> either (const tr) id (treeRemove tr (eKey e)))
    row' <- planRow (Just m) pageSizeDefault key vals' (Just (eRow e)) (Just changed) (tblPrimaryKey t)
    writeIORef replRef (M.insert key (Entry key row') repl)
    modifyIORef' orderRef (key :)
    retAdd ret (Just vals) (Just vals')
  order <- reverse <$> readIORef orderRef
  repl <- readIORef replRef
  forM_ order $ \k -> do
    let entry = repl M.! k
    tr <- readIORef treeRef
    when (isJust (treeGet tr k)) $ throwIO (sqlError "23505" ("duplicate key value violates unique constraint \"" ++ tblName t ++ "_pkey\""))
    tr' <- either throwIO pure (treePut tr entry)
    writeIORef treeRef tr'
    ph <- readIORef physRef
    ph' <- either throwIO pure (treePut ph entry)
    writeIORef physRef ph'
  changes <- reverse <$> readIORef changesRef
  if null order
    then do
      out <- retFinish m ret
      pure (out, snap)
    else do
      phys <- readIORef physRef
      t' <- applyIndexChanges (not pkAssigned) t {tblRows = phys} (perIndex (length (tblIndexes t)) changes)
      out <- retFinish m ret
      pure (out, putTable t' snap)

_unused :: (Int64, Maybe Int)
_unused = (0, find (const True) [])
