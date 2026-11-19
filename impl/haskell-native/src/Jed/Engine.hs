-- | Statement execution: prepare a parsed statement against the current snapshot, run it under a
-- fresh cost meter, and return a fully drained result (the corpus observes rows, types, names and
-- the final cost only after draining — cost.md "cost-invariant-under-full-drain").
module Jed.Engine
  ( Database (..)
  , QueryResult (..)
  , newMemoryDatabase
  , attachMemory
  , newSession
  , runSql
  , Handle (..)
  ) where

import Control.Exception (catch, throwIO)
import Control.Monad (forM, forM_, unless, when)
import Data.IORef
import Data.List (isInfixOf)
import Data.Int (Int64)
import Data.Maybe (fromMaybe, isJust)
import qualified Data.Map.Strict as M
import Jed.Ast
import Jed.AstUtil
import Jed.Collation (registerCollation)
import Jed.Env
import Jed.Error
import Jed.Expr
import Jed.Gen.Costs
import Jed.Meter
import Jed.Parser
import Jed.Resolve
import Jed.Session
import Jed.Types
import Jed.Utf8 (utf8Length)
import Jed.Value
import Jed.Catalog
import Jed.Storage.Tree (scanPageCount)
import Jed.Privileges
import Jed.Exec
import Jed.Query (QCtx, baseHooks, catalogNames)

data Database = Database
  { dbEnv :: IORef Environment
  , dbCommitted :: IORef Snapshot
  }

data Handle = Handle {hDb :: Database, hSession :: Session, hTx :: TxState}

data QueryResult = QueryResult
  { qrNames :: [String]
  , qrTypes :: [SqlType]
  , qrRows :: [[Value]]
  , qrCost :: Int64
  }

newMemoryDatabase :: Environment -> IO Database
newMemoryDatabase env = do
  -- the key encoder reads a collated column's sort-key function by name
  mapM_ (registerCollation . snd) (envCollations env)
  Database <$> newIORef env <*> newIORef emptySnapshot

-- | Attach a fresh, empty in-memory database under `name` (attached-databases.md §4): taken
-- verbatim; `main` / `temp` and an attached name are 42710.
attachMemory :: Database -> String -> IO ()
attachMemory db name = do
  snap <- readIORef (dbCommitted db)
  when (name `elem` ["main", "temp"] || name `elem` snAttached snap) $
    throwIO (sqlError "42710" ("database \"" ++ name ++ "\" is already attached"))
  writeIORef (dbCommitted db) snap {snAttached = snAttached snap ++ [name]}

newSession :: Database -> IO Handle
newSession db = Handle db <$> newSessionState <*> newTxState

-- | Parse and execute one statement with bound parameters. Errors carry the accrued cost.
runSql :: Handle -> String -> [Value] -> IO QueryResult
runSql h sql args = do
  st <- readIORef (sesSettings (hSession h))
  when (stMaxSqlLength st > 0 && fromIntegral (utf8Length sql) > stMaxSqlLength st) $
    throwIO (sqlError "54000" "SQL text exceeds input length limit")
  -- a parse error inside a transaction block fails the block too (transactions.md)
  stmt <- case parseStatement sql of
    Right x -> pure x
    Left e -> do
      inBlock <- isJust <$> readIORef (txWorking (hTx h))
      when inBlock $ writeIORef (txFailed (hTx h)) True
      throwIO e
  env <- readIORef (dbEnv (hDb h))
  meter <- newMeter (sesCost (hSession h)) (stMaxCost st) (stMaxQueryMemory st) (stMaxScalarBytes st) (stZone st) env (stVariables st)
  -- the depth of each relation reference in the text, read (lazily) at a view reference
  writeIORef (mRefDepths meter) (maybe M.empty (M.fromListWith max . snd) (nestingOf False sql))
  let withCost act =
        act `catch` \(e :: SqlError) -> do
          c <- meterCost meter
          throwIO e {errCost = toInteger c}
  withCost $ do
    guard meter
    (names, types, rows) <- execute h meter stmt args
    c <- meterCost meter
    pure (QueryResult names types rows c)

execute :: Handle -> Meter -> Statement -> [Value] -> IO ([String], [SqlType], [[Value]])
execute h meter stmt args = do
  st <- readIORef (sesSettings (hSession h))
  working <- readIORef (txWorking (hTx h))
  snap <- maybe (readIORef (dbCommitted (hDb h))) pure working
  preflight (Envelope (stDefaultPrivileges st) (stGrants st) (stRevokes st) (stAllowDdl st) (fromMaybe (stAllowDdl st) (stAllowTempDdl st))) catalogNames snap stmt
  committed0 <- readIORef (dbCommitted (hDb h))
  seqHist0 <- readIORef (txSeqHistory (hTx h))
  r <- executeStatement (dbCommitted (hDb h)) (hTx h) hooksFor meter stmt args
  -- statement-end parameter checks (api.md §5): a failure undoes the statement — the autocommit
  -- publish, or the block's working state (and fails the block)
  let undo e = do
        case working of
          Nothing -> writeIORef (dbCommitted (hDb h)) committed0
          Just w -> writeIORef (txWorking (hTx h)) (Just w) >> writeIORef (txFailed (hTx h)) True
        writeIORef (txSeqHistory (hTx h)) seqHist0
        throwIO (e :: SqlError)
  case stmt of
    -- a view body has no parameters (42P02)
    SCreateView {} -> do
      use <- readIORef (mParamUse meter)
      case M.lookupMin use of
        Just (i, _) -> undo (sqlError "42P02" ("there is no parameter $" ++ show i))
        Nothing -> pure ()
    SExplain {} -> pure () -- plain EXPLAIN plans without values; ANALYZE checks as it runs
    STransaction {} -> pure ()
    _ -> paramCheck meter True (length args) `catch` undo
  -- max_temp_storage_bytes (temp-tables.md §7): after a statement that writes a temp table, the
  -- temp domain's page bytes may not exceed the ceiling (54P03, the statement undone)
  when (stMaxTempStorage st > 0) $ do
    after <- readIORef (txWorking (hTx h)) >>= maybe (readIORef (dbCommitted (hDb h))) pure
    let tempBytes s = sum [ toInteger (scanPageCount (tblRows t) + sum (map (scanPageCount . ixTree) (tblIndexes t))) * toInteger pageSizeDefault
                          | t <- M.elems (snTables s), tblTemp t ]
        isTemp n = maybe False tblTemp (M.lookup n (snTables snap))
        writesTemp = case stmt of
          SInsert {} -> isTemp (last (insTable stmt))
          SUpdate {} -> isTemp (last (updTable stmt))
          SDelete {} -> isTemp (last (delTable stmt))
          SMerge {} -> isTemp (last (mrgTable stmt))
          _ -> tempBytes after /= tempBytes snap
    when (writesTemp && tempBytes after > toInteger (stMaxTempStorage st)) $
      undo (sqlError "54P03" "temporary storage limit exceeded")
  pure (erNames r, erTypes r, erRows r)

hooksFor :: QCtx -> Hooks
hooksFor ctx = baseHooks ctx noHooks

-- | FROM-less SELECT over the one virtual row (grammar.md §34): no scan units.
selectNoFrom :: Handle -> Meter -> Select -> [Value] -> IO ([String], [SqlType], [[Value]])
selectNoFrom _ meter sel args = do
  when (selHasGroup sel || isJust' (selHaving sel) || not (null (selDistinctOn sel))) $
    throwIO (featureNotSupported "relational query execution is not implemented yet")
  frame <- newFrame
  r <- newResolver args [] frame Nothing noHooks (Just meter)
  let items = selItems sel
  projections <- forM items $ \it -> resolveFolded r (itemExpr it) Nothing
  let names = [maybe (outputName (itemExpr it)) id (itemAlias it) | it <- items]
  wh <- case selWhere sel of
    Nothing -> pure Nothing
    Just w -> do
      e <- resolveFolded r w (Just tBool)
      e' <- case w of
        Binary "and" _ _ -> resolveFoldedFilter r w
        _ -> pure e
      when (exType e' /= tBool) $ throwIO (typeMismatch "argument of WHERE must be type boolean")
      pure (Just e')
  -- ORDER BY over one row needs no comparison; validate ordinals
  forM_' (selOrder sel) $ \o -> case oExpr o of
    Lit LInteger t -> do
      n <- either throwIO pure (parseIntegerLiteral t)
      when (n < 1 || n > toInteger (length projections)) $ throwIO (sqlError "42P10" ("ORDER BY position " ++ show n ++ " is not in select list"))
    ColName [n] | n `elem` names -> pure ()
    e -> () <$ resolve r e Nothing
  lim <- mapM (\l -> resolve r l (Just tI64)) (selLimit sel)
  off <- mapM (\l -> resolve r l (Just tI64)) (selOffset sel)
  take' <- bound lim maxBound "2201W"
  skip <- bound off 0 "2201X"
  let contradiction = case wh of
        Just e | Just v <- exFolded e -> isNull v || not (boolOf v)
        _ -> False
  if take' == 0 || contradiction
    then pure (names, map exType projections, [])
    else do
      guard meter
      ok <- case wh of
        Nothing -> pure True
        Just e -> do
          v <- exRun e meter
          pure (not (isNull v) && boolOf v)
      if not ok || skip /= 0
        then pure (names, map exType projections, [])
        else do
          chargeN meter costRowProduced
          vals <- mapM (\e -> exRun e meter) projections
          pure (names, map exType projections, [vals])
  where
    isJust' = maybe False (const True)
    bound Nothing d _ = pure d
    bound (Just e) d st = do
      v <- exRun e meter
      if isNull v
        then pure d
        else do
          let n = intOf v
          when (n < 0) $ throwIO (sqlError st (if st == "2201W" then "LIMIT must not be negative" else "OFFSET must not be negative"))
          pure n
    forM_' xs f = mapM_ f xs

resolveFoldedFilter :: Resolver -> Expr -> IO Expression
resolveFoldedFilter r w = do
  old <- readIORef (rFold r)
  writeIORef (rFold r) True
  e <- filterPredicate r w
  writeIORef (rFold r) old
  pure e

_unusedMap :: M.Map Int Int
_unusedMap = M.empty

_unusedUnless :: IO ()
_unusedUnless = unless True (pure ())
